package plugins

import (
	"maps"

	"github.com/dop251/goja"
)

// SetServiceStateFn wires host.serviceState to the Manager's State lookup.
func (r *ProtocolRunner) SetServiceStateFn(fn func(plugin, id string) (ServiceState, bool)) {
	r.mu.Lock()
	r.serviceStateFn = fn
	r.mu.Unlock()
}

// SetServiceLogTailFn wires host.serviceLogTail to the Manager's log reader.
func (r *ProtocolRunner) SetServiceLogTailFn(fn func(plugin, id string, offset int64) (string, int64, bool)) {
	r.mu.Lock()
	r.serviceLogTailFn = fn
	r.mu.Unlock()
}

// Notify hands the module a daemon-authored frame as if a client had sent
// it: the same loop entry the hub uses, so onMessage sees it in order. After
// the loop was terminated the job is dropped, never run on a dead VM.
func (r *ProtocolRunner) Notify(payload string) {
	r.loop.RunOnLoop(func(*goja.Runtime) {
		if r.frameCB != nil {
			r.frameCB(payload)
		}
	})
}

func (r *ProtocolRunner) serviceState(id string) goja.Value {
	r.mu.Lock()
	fn := r.serviceStateFn
	r.mu.Unlock()
	if fn == nil {
		return goja.Null()
	}
	st, ok := fn(r.Plugin, id)
	if !ok {
		return goja.Null()
	}
	return r.vm.ToValue(serviceStateToMap(st))
}

// serviceLogTail is the goja face of host.serviceLogTail(id, offset): the
// service's log content from offset plus the offset to read next, or null
// when unwired or when the service has no log file (never spawned). {data,
// nextOffset} mirrors the Go tuple the Manager returns.
func (r *ProtocolRunner) serviceLogTail(id string, offset int64) goja.Value {
	r.mu.Lock()
	fn := r.serviceLogTailFn
	r.mu.Unlock()
	if fn == nil {
		return goja.Null()
	}
	data, next, ok := fn(r.Plugin, id, offset)
	if !ok {
		return goja.Null()
	}
	obj := r.vm.NewObject()
	_ = obj.Set("data", data)
	_ = obj.Set("nextOffset", next)
	return obj
}

// serviceStateToMap renders a state with the JSON tag names the module reads
// (hostPort/env, not goja's exported HostPort/Env) and omits zero fields so
// the card never sees "hostPort":0. env is cloned: a Go map handed to goja
// is live, and the module must not write back into the Manager's copy.
func serviceStateToMap(st ServiceState) map[string]any {
	m := map[string]any{"id": st.ID, "state": st.State}
	if st.HostPort > 0 {
		m["hostPort"] = st.HostPort
	}
	if st.ProxyPort > 0 {
		m["proxyPort"] = st.ProxyPort
	}
	if st.Error != "" {
		m["error"] = st.Error
	}
	if len(st.Env) > 0 {
		m["env"] = maps.Clone(st.Env)
	}
	if st.RSS > 0 {
		m["rssBytes"] = st.RSS
	}
	if st.StartedAt > 0 {
		m["startedAt"] = st.StartedAt
	}
	return m
}
