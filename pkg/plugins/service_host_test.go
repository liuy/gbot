package plugins

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// nthPayload returns the n-th (1-based) frame's payload, waiting for it.
func nthPayload(t *testing.T, e *hostEnv, n int) string {
	t.Helper()
	frames := e.sink.waitFrames(n, 3*time.Second)
	if len(frames) != n {
		t.Fatalf("frames = %q, want exactly %d", frames, n)
	}
	return frames[n-1][1:]
}

func parseJSONObject(t *testing.T, payload string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		t.Fatalf("payload %q is not a JSON object: %v", payload, err)
	}
	return m
}

// host.serviceState is null while unwired and for an unknown id; once wired
// it exposes the state under the JSON tag names with zero fields omitted
// (goja's exported-field mapping would read HostPort/Env instead).
func TestHostServiceStateShape(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) { ch.send(JSON.stringify(host.serviceState(m.slice(6)))) })
`)
	e.send("probe:oc")
	e.want(t, "null")

	e.runner.SetServiceStateFn(func(plugin, id string) (ServiceState, bool) {
		if plugin != "plug" {
			t.Errorf("serviceStateFn plugin = %q, want plug", plugin)
		}
		switch id {
		case "oc":
			return ServiceState{ID: "oc", State: "ready", HostPort: 34567, Env: map[string]string{"T": "v"}}, true
		case "zero":
			return ServiceState{ID: "zero", State: "starting"}, true
		case "edge":
			return ServiceState{ID: "edge", State: "crashed", HostPort: 1, ProxyPort: 1, Error: "boom"}, true
		}
		return ServiceState{}, false
	})

	e.send("probe:oc")
	got := parseJSONObject(t, nthPayload(t, e, 2))
	want := map[string]any{"id": "oc", "state": "ready", "hostPort": float64(34567), "env": map[string]any{"T": "v"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("serviceState = %v, want %v", got, want)
	}

	e.send("probe:zero")
	if got := parseJSONObject(t, nthPayload(t, e, 3)); !reflect.DeepEqual(got, map[string]any{"id": "zero", "state": "starting"}) {
		t.Errorf("zero serviceState = %v, want only id and state", got)
	}

	// Port 1 is a legal ephemeral value: the zero guards must not swallow it,
	// and proxyPort/error appear whenever set.
	e.send("probe:edge")
	got = parseJSONObject(t, nthPayload(t, e, 4))
	want = map[string]any{"id": "edge", "state": "crashed", "hostPort": float64(1), "proxyPort": float64(1), "error": "boom"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("edge serviceState = %v, want %v", got, want)
	}

	e.send("probe:nope")
	if got := nthPayload(t, e, 5); got != "null" {
		t.Errorf("unknown serviceState = %q, want null", got)
	}

	// The live-process facts ride under their JSON names and stay omitted
	// when zero (Windows, or a dead process — the card reads "no number").
	e.runner.SetServiceStateFn(func(plugin, id string) (ServiceState, bool) {
		switch id {
		case "live":
			return ServiceState{ID: "live", State: "ready", RSS: 2656 * 1024, StartedAt: 1700000000}, true
		case "dead":
			return ServiceState{ID: "dead", State: "ready"}, true
		}
		return ServiceState{}, false
	})
	e.send("probe:live")
	if got := parseJSONObject(t, nthPayload(t, e, 6)); !reflect.DeepEqual(got, map[string]any{"id": "live", "state": "ready", "rssBytes": float64(2656 * 1024), "startedAt": float64(1700000000)}) {
		t.Errorf("live serviceState = %v, want rssBytes and startedAt", got)
	}
	e.send("probe:dead")
	if got := parseJSONObject(t, nthPayload(t, e, 7)); !reflect.DeepEqual(got, map[string]any{"id": "dead", "state": "ready"}) {
		t.Errorf("dead serviceState = %v, want the live facts omitted", got)
	}
}

// host.serviceLogTail is null while unwired and for a log-less service; once
// wired it answers {data, nextOffset} — the Monitor's incremental source.
func TestHostServiceLogTailShape(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel('plug')
ch.onMessage(function(m) { var o = JSON.parse(m); ch.send(JSON.stringify(host.serviceLogTail(o.id, o.offset))) })
`)
	e.send(`{"id":"oc","offset":0}`)
	e.want(t, "null")

	e.runner.SetServiceLogTailFn(func(plugin, id string, offset int64) (string, int64, bool) {
		if plugin != "plug" {
			t.Errorf("serviceLogTailFn plugin = %q, want plug", plugin)
		}
		if id != "oc" {
			t.Errorf("serviceLogTailFn id = %q, want oc", id)
		}
		if offset > 10 {
			return "", 0, false
		}
		if offset != 7 {
			t.Errorf("offset = %d, want 7", offset)
		}
		return "body", 12, true
	})
	e.send(`{"id":"oc","offset":7}`)
	if got := parseJSONObject(t, nthPayload(t, e, 2)); !reflect.DeepEqual(got, map[string]any{"data": "body", "nextOffset": float64(12)}) {
		t.Errorf("serviceLogTail = %v, want {data, nextOffset}", got)
	}
	e.send(`{"id":"oc","offset":11}`)
	if got := nthPayload(t, e, 3); got != "null" {
		t.Errorf("log-less serviceLogTail = %q, want null", got)
	}
}

// A non-integer or negative offset is a module error: it throws, like the
// other host APIs whose argument the module computed itself.
func TestHostServiceLogTailOffsetValidation(t *testing.T) {
	e := loadWith(t, `
var ch = host.channel()
var EXPR = {}
EXPR.frac = function () { return host.serviceLogTail('oc', 1.5) }
EXPR.neg = function () { return host.serviceLogTail('oc', -1) }
EXPR.str = function () { return host.serviceLogTail('oc', '7') }
ch.onMessage(function (m) {
  try { ch.send('ok:' + String(EXPR[m]())) } catch (e) { ch.send('throw:' + e.message) }
})
`)
	e.runner.SetServiceLogTailFn(func(string, string, int64) (string, int64, bool) { return "", 0, true })
	for i, want := range []string{
		`throw:serviceLogTail: offset must be a non-negative integer, got 1.5`,
		`throw:serviceLogTail: offset must be a non-negative integer, got -1`,
		`throw:serviceLogTail: offset must be a non-negative integer, got string`,
	} {
		e.send([]string{"frac", "neg", "str"}[i])
		e.wantNth(t, i+1, want)
	}
}

// Notify delivers a daemon-authored frame through the same loop entry the hub
// uses, so onMessage sees it exactly like a client frame.
func TestHostNotifyReachesOnMessage(t *testing.T) {
	e := loadWith(t, `
var got = null
var ch = host.channel('plug')
ch.onMessage(function(m) { got = m; ch.send('got:' + got) })
`)
	e.runner.Notify(`{"type":"service"}`)
	e.want(t, `got:{"type":"service"}`)
}
