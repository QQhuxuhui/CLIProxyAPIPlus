//go:build race

package webtext

// costTimeoutScale widens wall-clock bounds of cost tests under the race detector.
const costTimeoutScale = 10
