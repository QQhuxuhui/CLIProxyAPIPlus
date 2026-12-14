package webimage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// uploadServer scripts the three upload steps; a non-zero status fails the step.
func uploadServer(t *testing.T, createStatus, putStatus, processStatus int, seen map[string]map[string]any) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decode := func(name string) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if seen != nil {
				seen[name] = body
			}
		}
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `<!doctype html>`)
		case "/backend-api/files":
			decode("create")
			if createStatus != 0 {
				w.WriteHeader(createStatus)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","file_id":"file_zip","upload_url":%q}`, server.URL+"/upload/file_zip")
		case "/upload/file_zip":
			data, _ := io.ReadAll(r.Body)
			if seen != nil {
				seen["put"] = map[string]any{"bytes": len(data), "type": r.Header.Get("Content-Type")}
			}
			if putStatus != 0 {
				w.WriteHeader(putStatus)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case "/backend-api/files/process_upload_stream":
			decode("process")
			if processStatus != 0 {
				w.WriteHeader(processStatus)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"event\":\"file.processing.file_ready\"}\n\ndata: {\"event\":\"file.processing.completed\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func uploadTestExecutor(t *testing.T, baseURL string) *Executor {
	t.Helper()
	cfg := &config.Config{}
	cfg.SetWebImageDefaults()
	executor := NewExecutor(cfg, WithBaseURL(baseURL))
	t.Cleanup(executor.Close)
	return executor
}

func TestUploadFileSendsADocumentAttachment(t *testing.T) {
	seen := map[string]map[string]any{}
	server := uploadServer(t, 0, 0, 0, seen)
	executor := uploadTestExecutor(t, server.URL)
	file := InputFile{Filename: "images.zip", MIMEType: "application/zip", Data: []byte("PK-archive-bytes")}
	ref, errUpload := executor.UploadFile(context.Background(), Credentials{AccessToken: "token", AuthID: "auth"}, file)
	if errUpload != nil {
		t.Fatal(errUpload)
	}
	if ref.Part != nil {
		t.Fatalf("a document attachment has no content part: %+v", ref.Part)
	}
	if ref.Attachment["id"] != "file_zip" || ref.Attachment["name"] != "images.zip" || ref.Attachment["size"] != len(file.Data) || ref.Attachment["mime_type"] != "application/zip" {
		t.Fatalf("attachment = %+v", ref.Attachment)
	}
	create := seen["create"]
	if create["use_case"] != "my_files" || create["file_name"] != "images.zip" || create["mime_type"] != "application/zip" || create["file_size"] != float64(len(file.Data)) {
		t.Fatalf("create body = %+v", create)
	}
	if seen["put"]["bytes"] != len(file.Data) || seen["put"]["type"] != "application/zip" {
		t.Fatalf("put = %+v", seen["put"])
	}
	process := seen["process"]
	if process["file_id"] != "file_zip" || process["use_case"] != "my_files" || process["index_for_retrieval"] != false {
		t.Fatalf("process body = %+v", process)
	}
}

func TestUploadFileRejectsAnInvalidFile(t *testing.T) {
	server := uploadServer(t, 0, 0, 0, nil)
	executor := uploadTestExecutor(t, server.URL)
	for _, file := range []InputFile{{Filename: "a.zip", MIMEType: "application/zip"}, {MIMEType: "application/zip", Data: []byte("x")}, {Filename: "a.zip", Data: []byte("x")}} {
		if _, errUpload := executor.UploadFile(context.Background(), Credentials{AccessToken: "token"}, file); errUpload == nil || IsUploadLimit(errUpload) {
			t.Fatalf("file %+v: err = %v", file, errUpload)
		}
	}
}

// The account upload limit: a 429 of the create or the process step of a
// document upload. A failed PUT to the storage URL is not an account limit,
// and the process step of an inline image keeps its old classification.
func TestUploadLimitClassification(t *testing.T) {
	file := InputFile{Filename: "images.zip", MIMEType: "application/zip", Data: []byte("PK")}
	creds := Credentials{AccessToken: "token", AuthID: "auth"}
	for _, tc := range []struct {
		name                 string
		create, put, process int
		limit                bool
	}{
		{"create 429", http.StatusTooManyRequests, 0, 0, true},
		{"process 429", 0, 0, http.StatusTooManyRequests, true},
		{"put 429", 0, http.StatusTooManyRequests, 0, false},
		{"create 500", http.StatusInternalServerError, 0, 0, false},
	} {
		server := uploadServer(t, tc.create, tc.put, tc.process, nil)
		_, errUpload := uploadTestExecutor(t, server.URL).UploadFile(context.Background(), creds, file)
		if errUpload == nil || IsUploadLimit(errUpload) != tc.limit {
			t.Fatalf("%s: err = %v limit = %t", tc.name, errUpload, IsUploadLimit(errUpload))
		}
	}

	server := uploadServer(t, 0, 0, http.StatusTooManyRequests, nil)
	png := webImageTestPNG(t, 4, 6)
	_, errInline := uploadTestExecutor(t, server.URL).UploadImages(context.Background(), creds, []InputImage{{Filename: "a.png", MIMEType: "image/png", Data: png, Width: 4, Height: 6}})
	if errInline == nil || IsUploadLimit(errInline) {
		t.Fatalf("inline process 429: err = %v", errInline)
	}
}
