package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestPanelLLM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer fixture-secret" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"data":[{"id":"test"}]}`))
	}))
	defer srv.Close()
	c := configurationFixture(t, `{"llm_model":"main","llm_profiles":{"old":{"base_url":"https://example.org?token=hidden-value","model":"old"}}}`)
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{Configuration: c})
	call := func(path, body string, status int) string {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		w := diagnosticAPIRequest(mux, method, "llm"+path, body, "application/json")
		if w.Code != status || strings.Contains(w.Body.String(), "fixture-secret") || strings.Contains(w.Body.String(), "hidden-value") {
			t.Fatalf("unexpected status or response content for %s (%d)", path, w.Code)
		}
		var state struct {
			Revision string `json:"revision"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		return state.Revision
	}
	rev := call("", "", 200)
	if rev == "" {
		t.Fatal("missing revision")
	}
	save := `{"revision":"` + rev + `","name":"service","connection":{"api":"responses","base_url":"` + srv.URL + `"}}`
	next := call("", save, 200)
	call("", save, 409)
	beforeKey := next
	next = call("/key", `{"revision":"`+next+`","name":"service","key":"fixture-secret"}`, 200)
	call("/key", `{"revision":"`+beforeKey+`","name":"service","key":""}`, 409)
	call("", `{"revision":"`+next+`","name":"another","connection":{"api":"responses","base_url":"https://example.org","api_key_env":"HOME"}}`, 400)
	call("/check", `{"revision":"`+next+`","name":"service"}`, 200)
	call("", `{"revision":"`+next+`","name":"fast","profile":{"connection":"service","model":"test","reasoning_effort":"low"}}`, 200)
	raw, _ := os.ReadFile(c.path)
	if strings.Contains(string(raw), "fixture-secret") || !strings.Contains(string(raw), "hidden-value") {
		t.Fatal("configuration leaked key or lost legacy profile")
	}
	cfg, err := readConfig(c.path)
	if err != nil || cfg.LLMProfiles["fast"].Model != "test" {
		t.Fatal("profile missing")
	}

	client := profilesForFile(cfg, c.path)["fast"].LLM.(*llm.Client)
	if client.APIKey != "fixture-secret" {
		t.Fatal("missing key at startup")
	}
	conn := cfg.LLMConnections["service"]
	info, err := os.Stat(providerKeyPath(c.path, "service", conn))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("wrong key permissions")
	}
	conn.BaseURL = "https://example.org"
	if providerKey(c.path, "service", conn) != "" {
		t.Fatal("key followed a changed endpoint")
	}
	saved := call("", "", 200)
	call("", `{"revision":"`+saved+`","name":"service","remove":"connection"}`, 400)
	call("/key", `{"revision":"`+saved+`","name":"service","key":""}`, 200)
	if providerKey(c.path, "service", cfg.LLMConnections["service"]) != "" {
		t.Fatal("key not cleared")
	}
}
