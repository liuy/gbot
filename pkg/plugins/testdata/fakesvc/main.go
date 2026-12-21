// Command fakesvc is the test double for managed service binaries: the
// lifecycle tests need a real process that serves HTTP on $PORT and can
// crash, hang, or fail health checks on demand — without pulling the 250 MB
// Open Connector release into a unit test. It is built by the tests that
// spawn it (go build), never shipped.
//
// Configuration is flags plus the PORT env the Manager injects — no test
// markers in the environment, so a misconfigured spawn can never be mistaken
// for a test run. The state file lands beside the binary, where the staging
// test already knows to look.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	port := os.Getenv("PORT")
	if port == "" {
		fmt.Fprintln(os.Stderr, "fakesvc: PORT is required")
		os.Exit(2)
	}
	mode := flag.String("mode", "ok", "ok|exit|hang|unhealthy|slow|gate|flip|stubborn")
	gate := flag.String("gate", "", "gate/flip modes key their verdict on this file's existence")
	// The log-continuity tests need output written AFTER the spawning daemon
	// is gone, and the only writes then are the requests the next daemon
	// itself makes — so each request can add its line to service.log.
	logRequests := flag.Bool("log-requests", false, "write one stdout line per request")
	// The fixed-port vocabulary: an argsFile service takes its endpoint from
	// --port in its arguments (the Manager probes exactly that port), so the
	// fake must honor it like the real speech binary does.
	portFlag := flag.String("port", "", "bind this port instead of the PORT env")
	flag.Parse()
	if *portFlag != "" {
		port = *portFlag
	}

	switch *mode {
	case "exit":
		fmt.Fprintln(os.Stderr, "boom")
		os.Exit(1)
	case "hang":
		select {}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakesvc: listen:", err)
		os.Exit(3)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakesvc: PORT:", err)
		os.Exit(2)
	}

	// SIGTERM is registered before the state file exists: a stop landing
	// right after the listener must not race the handler into a
	// default-action kill. Windows never delivers SIGTERM (stop is
	// TerminateProcess), so the handler is inert there.
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	if *mode != "stubborn" {
		go func() {
			<-term
			fmt.Println("terminating")
			os.Exit(0)
		}()
	}

	// Latched at startup: a process started while the gate is already there
	// never flips, so the respawn after a flip can reach ready.
	armed := *mode == "flip" && !fileExists(*gate)

	// The full environ and argv let tests assert the Manager passed the
	// manifest env (GBOT_PROXY substitution, injected PORT) and the binary
	// args without a dedicated endpoint.
	env := map[string]string{}
	for _, kv := range os.Environ() {
		key, val, _ := strings.Cut(kv, "=")
		env[key] = val
	}
	state, err := json.Marshal(map[string]any{
		"pid":  os.Getpid(),
		"port": portNum,
		"env":  env,
		"argv": os.Args,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakesvc: encode state:", err)
		os.Exit(4)
	}
	statePath := filepath.Join(filepath.Dir(os.Args[0]), "state.json")
	// Temp+rename, like the production state write: a reader that polls for
	// existence (waitForHelper) must never catch the file half-written under
	// load — the mutate baseline did, once, at 16-way parallelism.
	tmpPath := statePath + ".tmp"
	if err := os.WriteFile(tmpPath, state, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "fakesvc: write state:", err)
		os.Exit(4)
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		fmt.Fprintln(os.Stderr, "fakesvc: rename state:", err)
		os.Exit(4)
	}
	fmt.Println("fakesvc listening on " + port)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if *logRequests {
			// Printed before the response: a probe whose 200 the Manager saw
			// has always already added its line to the output stream.
			fmt.Println("fakesvc health " + time.Now().Format("15:04:05.000000"))
		}
		unhealthy := false
		switch *mode {
		case "unhealthy":
			unhealthy = true
		case "gate":
			unhealthy = !fileExists(*gate)
		case "flip":
			unhealthy = armed && fileExists(*gate)
		case "slow":
			time.Sleep(500 * time.Millisecond) // REAL-TIME: the delay is the mode's whole point
		}
		if unhealthy {
			http.Error(w, "unhealthy", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/api/connections", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "[]")
	})
	// Wiring tests register the MCP server against this URL and expect the
	// live connect to fail in one round trip.
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	// The helper is the proxy's upstream, so it reports the header the proxy sent.
	mux.HandleFunc("/echo-auth", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get("Authorization"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	if err := http.Serve(ln, mux); err != nil {
		fmt.Fprintln(os.Stderr, "fakesvc: serve:", err)
		os.Exit(5)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
