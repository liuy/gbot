// Command fakespeech is the test double for the locally built speech binary
// (the Manager-path tests need a real process that binds the --port its args
// carry, answers /health for the probe, prints the real 0.20.0 log shapes
// for the Monitor parser, and dies on the group SIGTERM — without pulling a
// multi-GB model runtime into a unit test). It is built by the tests that
// stage it, never shipped.
//
// Subcommands mirror the real CLI: serve (the managed background process),
// devices/models --json (the card's query spawns), pull (untouched here, the
// unit tests cover it with programmable procs). The state file lands beside
// the binary — the staged ~/.gbot/bin — where the tests already know to
// look; the cwd (the Manager's service dir) is off-limits because the
// Manager keeps its own registration state.json there.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "fakespeech: a subcommand is required")
		os.Exit(2)
	}
	switch args[0] {
	case "devices":
		fmt.Println("ggml: backend init noise")
		fmt.Println(`{"devices":[{"name":"CPU","description":"Intel(R) Xeon(R) CPU E5-2696 v3","kind":"cpu"},{"name":"CUDA0","description":"NVIDIA GeForce RTX 4060 Ti","kind":"gpu"}]}`)
		return
	case "models":
		fmt.Println(`{"version":"0.20.0","models":[{"name":"qwen3-asr-0.6b","task":"recognition","type":"Q8_0","files":[{"type":"Q8_0","size":840000000,"fetched":true}]},{"name":"qwen3-asr-1.7b","task":"recognition","type":"Q8_0","files":[{"type":"Q8_0","size":2180000000,"fetched":false}]}]}`)
		return
	case "serve":
	case "pull":
		fmt.Println("Fetching, then nothing: the integration tests drive pulls through unit-test doubles")
		return
	default:
		fmt.Fprintf(os.Stderr, "fakespeech: unknown subcommand %q\n", args[0])
		os.Exit(2)
	}

	port := 0
	for i, a := range args {
		if a == "--port" && i+1 < len(args) {
			port, _ = strconv.Atoi(args[i+1])
		}
		if v, ok := strings.CutPrefix(a, "--port="); ok {
			port, _ = strconv.Atoi(v)
		}
	}
	if port <= 0 || port > 65535 {
		fmt.Println("speech: io: --port must be 1-65535")
		os.Exit(2)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		// The real binary's port-taken line: the crash-error shape the card
		// quotes back through the Manager's log tail.
		fmt.Println("speech: io: cannot listen on 127.0.0.1:" + strconv.Itoa(port) + "; choose another --port or --host")
		os.Exit(1)
	}

	// The argv+pid witness, beside the binary (the staged ~/.gbot/bin) —
	// the cwd is the service dir, whose state.json belongs to the Manager's
	// registration witness and must not be overwritten.
	state, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "port": port, "argv": os.Args})
	if err := os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), "state.json"), state, 0o644); err != nil {
		fmt.Println("speech: state: " + err.Error())
		os.Exit(4)
	}

	fmt.Println("speech.cpp 0.20.0 · serve")
	fmt.Println("Ready at http://127.0.0.1:" + strconv.Itoa(port) + "/")
	fmt.Println(rowAt("17:01:13", "1.09", "0.183", "1 regions, 9 bytes of text"))
	fmt.Println(rowAt("18:49:49", "1.00", "0.424", "0 bytes of text"))
	// A synthesis row in the real serve's shape, so the Go-side hot path
	// exercises the TTS parsing too.
	fmt.Println("19:02:07  POST /v1/audio/speech            200     voice aiden, seed 7467155683952739: waited 0.000 s, time to first audio 0.046 s, 6.24 s of audio in 2.248 s")

	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	go func() {
		<-term
		fmt.Println("terminating")
		os.Exit(0)
	}()

	// One fresh request row per health probe: the Manager probes every poll,
	// so the log grows and the Monitor's incremental reads have something new
	// to parse each round.
	var seq int
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		seq++
		fmt.Println(rowAt(time.Now().Format("15:04:05"),
			fmt.Sprintf("1.%02d", seq%90+1),
			fmt.Sprintf("0.%03d", 100+seq%800),
			"0 bytes of text"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	if err := http.Serve(ln, mux); err != nil {
		fmt.Println("speech: serve: " + err.Error())
		os.Exit(5)
	}
}

// rowAt is one request row in the real 0.20.0 shape: time, method+path,
// status, then the transcription detail (the regions form when regions is
// longer than the plain bytes fragment).
func rowAt(clock, audio, took, tail string) string {
	return clock + "  POST /v1/audio/transcriptions    200     " + audio +
		" s of audio at 16000 Hz: waited 0.001 s, " + tail + " in " + took + " s"
}
