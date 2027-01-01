//go:build js && wasm

// Command wallcron-wasm is the dashboard schedule preview bridge,
// compiled to WebAssembly by scripts/dashboard/build-wallcron-wasm.sh
// and run in a web worker. It exposes one global function,
// chronoverseSchedulePreview, which takes a JSON-encoded
// schedulepreview.Request and returns the JSON-encoded
// schedulepreview.Response. All logic lives in
// internal/pkg/schedulepreview, which native tests cover; this file
// only wires it to the JavaScript global scope and blocks, as a Go
// WebAssembly program must, so the registered callback stays alive.
//
// The blank time/tzdata import is mandatory here, not an
// optimization: a browser has no system zoneinfo for Go to read, so
// without the embedded database every named timezone would fail to
// load. The embedded data is also why the preview is advisory: the
// server reads its deployment image's tzdata package instead.
package main

import (
	"syscall/js"
	_ "time/tzdata"

	"github.com/hitesh22rana/chronoverse/internal/pkg/schedulepreview"
)

// previewCallback is the JavaScript-facing entrypoint. Anything but
// exactly one string argument is a classified invalid request, the
// same response malformed JSON gets, so the worker never has to
// distinguish bridge misuse from a bad request.
func previewCallback(_ js.Value, args []js.Value) any {
	if len(args) != 1 || args[0].Type() != js.TypeString {
		return schedulepreview.HandleJSON("")
	}
	return schedulepreview.HandleJSON(args[0].String())
}

func register() {
	js.Global().Set("chronoverseSchedulePreview", js.FuncOf(previewCallback))
}

// done blocks main for the worker's lifetime: a Go WebAssembly
// program that returns tears down its registered callbacks, so the
// preview would stop answering. Nothing closes it in production;
// the worker is terminated by the client instead. It is a variable
// so the js/wasm tests can close it and let main return, since a
// permanently blocked goroutine also blocks the test binary's exit
// under Node.
var done = make(chan struct{})

func main() {
	register()
	<-done
}
