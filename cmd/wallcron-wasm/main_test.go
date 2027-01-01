//go:build js && wasm

package main

import (
	"strings"
	"syscall/js"
	"testing"
	"time"
)

// These tests run only under GOOS=js GOARCH=wasm, through
// `make dashboard/wasm-coverage`, which also produces the coverage
// profile the whole-scope gate scores this command from: native
// package discovery cannot see a js/wasm-only command.

func TestPreviewCallback(t *testing.T) {
	valid := previewCallback(js.Undefined(), []js.Value{
		js.ValueOf(`{"expression":"0 9 * * *","timezone":"UTC","after":"2026-01-01T00:00:00Z"}`),
	})
	if text, ok := valid.(string); !ok || !strings.Contains(text, `"next":"2026-01-01T09:00:00Z"`) {
		t.Errorf("previewCallback(valid) = %v", valid)
	}
	for _, args := range [][]js.Value{
		{},
		{js.ValueOf("one"), js.ValueOf("two")},
		{js.ValueOf(42)},
	} {
		got := previewCallback(js.Undefined(), args)
		if text, ok := got.(string); !ok || !strings.Contains(text, `"errorKind":"invalid_request"`) {
			t.Errorf("previewCallback(%v) = %v, want invalid_request", args, got)
		}
	}
}

func TestMainRegistersPreview(t *testing.T) {
	// main blocks for the worker's lifetime by design; run it aside,
	// poll for the registration it performs first, and close done at
	// the end so main returns and the test binary can exit.
	go main()
	defer close(done)
	deadline := time.Now().Add(5 * time.Second)
	for js.Global().Get("chronoverseSchedulePreview").Type() != js.TypeFunction {
		if time.Now().After(deadline) {
			t.Fatal("main did not register chronoverseSchedulePreview")
		}
		time.Sleep(time.Millisecond)
	}
	got := js.Global().Call(
		"chronoverseSchedulePreview",
		`{"expression":"0 0 30 2 *","timezone":"UTC","after":"2026-01-01T00:00:00Z"}`,
	)
	if !strings.Contains(got.String(), `"errorKind":"no_occurrence"`) {
		t.Errorf("registered preview = %s, want no_occurrence", got.String())
	}
	// A named zone resolves from the embedded timezone database; a
	// browser provides no system zoneinfo to fall back on. Called
	// directly rather than through the JavaScript global: under
	// Node, loading a zone probes the filesystem through an async
	// callback that cannot fire while a JavaScript-invoked callback
	// is on the stack, while the browser's missing filesystem fails
	// fast to the embedded data. The Node smoke test covers the
	// registered global with a named zone.
	direct := previewCallback(js.Undefined(), []js.Value{
		js.ValueOf(`{"expression":"0 9 * * *","timezone":"America/Coyhaique","after":"2026-01-01T00:00:00Z"}`),
	})
	if text, ok := direct.(string); !ok || !strings.Contains(text, `"ok":true`) {
		t.Errorf("preview in America/Coyhaique = %v, want ok", direct)
	}
}
