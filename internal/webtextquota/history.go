package webtextquota

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"
)

const (
	// historyPoints is the number of minute points kept and reported (24 h).
	historyPoints    = 24 * 60
	historyCompactAt = 24 * time.Hour
)

// bucket is one minute of pool usage. Each persisted line holds the full
// value of its minute; when loading, the last line of a minute wins.
type bucket struct {
	Minute    time.Time `json:"minute"`
	Sent      int       `json:"sent"`
	Capped429 int       `json:"capped429"`
	// StreamLimit counts in-stream usage limits; it is not part of Capped429.
	StreamLimit int `json:"stream_limit,omitempty"`
}

type history struct {
	buckets     map[int64]*bucket
	dirty       map[int64]struct{}
	lastCompact time.Time
}

func newHistory() *history {
	return &history{buckets: map[int64]*bucket{}, dirty: map[int64]struct{}{}}
}

func minuteOf(t time.Time) time.Time {
	return t.UTC().Truncate(time.Minute)
}

func (h *history) add(at time.Time, sent, capped int) {
	item := h.bucketAt(at)
	item.Sent += sent
	item.Capped429 += capped
}

// addStreamLimit counts one in-stream usage limit in its own column.
func (h *history) addStreamLimit(at time.Time) {
	h.bucketAt(at).StreamLimit++
}

// bucketAt returns the bucket of at's minute, marked dirty.
func (h *history) bucketAt(at time.Time) *bucket {
	minute := minuteOf(at)
	key := minute.Unix()
	item := h.buckets[key]
	if item == nil {
		item = &bucket{Minute: minute}
		h.buckets[key] = item
	}
	h.dirty[key] = struct{}{}
	return item
}

// trim drops minutes older than the 1440-point range ending at now.
func (h *history) trim(now time.Time) {
	oldest := minuteOf(now).Add(-(historyPoints - 1) * time.Minute).Unix()
	for key := range h.buckets {
		if key < oldest {
			delete(h.buckets, key)
			delete(h.dirty, key)
		}
	}
}

func (h *history) takeDirty() []bucket {
	out := make([]bucket, 0, len(h.dirty))
	for key := range h.dirty {
		if item := h.buckets[key]; item != nil {
			out = append(out, *item)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Minute.Before(out[j].Minute) })
	return out
}

func (h *history) clearDirty() {
	h.dirty = map[int64]struct{}{}
}

func (h *history) all() []bucket {
	out := make([]bucket, 0, len(h.buckets))
	for _, item := range h.buckets {
		out = append(out, *item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Minute.Before(out[j].Minute) })
	return out
}

// points returns exactly 1440 minute points ending at now's minute, oldest
// first, with missing minutes filled with zeros.
func (h *history) points(now time.Time) []Point {
	end := minuteOf(now)
	out := make([]Point, historyPoints)
	for i := range historyPoints {
		minute := end.Add(-time.Duration(historyPoints-1-i) * time.Minute)
		point := Point{Minute: minute}
		if item := h.buckets[minute.Unix()]; item != nil {
			point.Sent = item.Sent
			point.Capped429 = item.Capped429
			point.StreamLimit = item.StreamLimit
		}
		out[i] = point
	}
	return out
}

// lastHour sums the 60 minutes ending at now's minute.
func (h *history) lastHour(now time.Time) (sent, capped, streamLimit int) {
	end := minuteOf(now)
	for i := range 60 {
		if item := h.buckets[end.Add(-time.Duration(i)*time.Minute).Unix()]; item != nil {
			sent += item.Sent
			capped += item.Capped429
			streamLimit += item.StreamLimit
		}
	}
	return sent, capped, streamLimit
}

func loadHistory(path string, now time.Time) (*history, error) {
	out := newHistory()
	file, errOpen := os.Open(path)
	if errors.Is(errOpen, os.ErrNotExist) {
		return out, nil
	}
	if errOpen != nil {
		return out, fmt.Errorf("open history: %w", errOpen)
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var item bucket
		// A partial last line after a crash is expected and safe to skip.
		if errParse := json.Unmarshal(scanner.Bytes(), &item); errParse != nil || item.Minute.IsZero() {
			continue
		}
		item.Minute = minuteOf(item.Minute)
		copied := item
		out.buckets[item.Minute.Unix()] = &copied
	}
	out.trim(now)
	if errScan := scanner.Err(); errScan != nil {
		return out, fmt.Errorf("read history: %w", errScan)
	}
	return out, nil
}

func encodeBuckets(items []bucket) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	for _, item := range items {
		if errEncode := encoder.Encode(item); errEncode != nil {
			return nil, fmt.Errorf("encode history: %w", errEncode)
		}
	}
	return buffer.Bytes(), nil
}

func appendHistory(path string, items []bucket) error {
	data, errEncode := encodeBuckets(items)
	if errEncode != nil {
		return errEncode
	}
	file, errOpen := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if errOpen != nil {
		return fmt.Errorf("open history: %w", errOpen)
	}
	_, errWrite := file.Write(data)
	errClose := file.Close()
	if errWrite != nil {
		return fmt.Errorf("write history: %w", errWrite)
	}
	if errClose != nil {
		return fmt.Errorf("close history: %w", errClose)
	}
	return nil
}

func rewriteHistory(path string, items []bucket) error {
	data, errEncode := encodeBuckets(items)
	if errEncode != nil {
		return errEncode
	}
	return writeFileAtomic(path, data)
}
