package wui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/liuy/gbot/pkg/reload"
)

type fakeSources struct {
	st reload.Status
	c  map[string]reload.SourceContent
}

func (f *fakeSources) Status() reload.Status { return f.st }
func (f *fakeSources) Content(id string) (reload.SourceContent, bool) {
	c, ok := f.c[id]
	return c, ok
}

func fixtureStatus() reload.Status {
	return reload.Status{
		Sources: []reload.Source{
			{ID: reload.SrcSettingsJSON, Name: "settings.json", Scope: reload.ScopeGlobal, State: reload.StateSynced, Paths: []string{"~/.gbot/settings.json"}},
			{ID: reload.SrcClaudeProject, Name: "CLAUDE.md", Scope: reload.ScopeProject, State: reload.StateStale, Paths: []string{"/tmp/p/CLAUDE.md"}},
		},
		Stale: 1,
	}
}

func fixtureContent() reload.SourceContent {
	return reload.SourceContent{ID: reload.SrcSettingsJSON, State: reload.StateSynced, Content: "{\"providers\":[]}\n"}
}

func TestReloadStatusRoute_ReturnsStatusAndNoStore(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, &fakeSources{st: fixtureStatus()})
	req := httptest.NewRequest(http.MethodGet, "/api/reload/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var got reload.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := fixtureStatus()
	if got.Stale != want.Stale {
		t.Errorf("Stale = %d, want %d", got.Stale, want.Stale)
	}
	if len(got.Sources) != len(want.Sources) {
		t.Fatalf("sources len = %d, want %d", len(got.Sources), len(want.Sources))
	}
	for i := range want.Sources {
		g, w := got.Sources[i], want.Sources[i]
		if g.ID != w.ID || g.Name != w.Name || g.Scope != w.Scope || g.State != w.State || !reflect.DeepEqual(g.Paths, w.Paths) {
			t.Errorf("sources[%d] = %+v, want %+v", i, g, w)
		}
	}
}

func TestReloadStatusRoute_PostIs405(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, &fakeSources{st: fixtureStatus()})
	req := httptest.NewRequest(http.MethodPost, "/api/reload/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func TestReloadStatusRoute_NilSrc503(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/reload/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("nil src status = %d, want 503", rec.Code)
	}
}

func TestReloadContentRoute_ReturnsContent(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, &fakeSources{c: map[string]reload.SourceContent{
		"settings_json": fixtureContent(),
	}})
	req := httptest.NewRequest(http.MethodGet, "/api/reload/content?id=settings_json", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var got reload.SourceContent
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got != fixtureContent() {
		t.Errorf("content = %+v, want %+v", got, fixtureContent())
	}
}

func TestReloadContentRoute_UnknownID400(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, &fakeSources{c: map[string]reload.SourceContent{}})
	for _, id := range []string{"", "../../etc/passwd", "SYSTEM.md"} {
		req := httptest.NewRequest(http.MethodGet, "/api/reload/content?id="+id, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("id=%q status = %d, want 400", id, rec.Code)
			continue
		}
		var got struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode id=%q: %v", id, err)
		}
		if got.Error != "unknown source id" {
			t.Errorf("id=%q error = %q, want %q", id, got.Error, "unknown source id")
		}
	}
}

func TestReloadContentRoute_PostIs405(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, &fakeSources{c: map[string]reload.SourceContent{}})
	req := httptest.NewRequest(http.MethodPost, "/api/reload/content?id=settings_json", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func TestReloadContentRoute_NilSrc503(t *testing.T) {
	mux := http.NewServeMux()
	RegisterReloadStatusRoutes(mux, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/reload/content?id=settings_json", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("nil src status = %d, want 503", rec.Code)
	}
}
