package main

import (
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestProfileConnections(t *testing.T) {
	t.Setenv("TEST_PROVIDER_KEY", "example")
	cfg, err := readConfig(configFile(t, `{
 "llm_connections":{"chat":{"api":"chat_completions","base_url":"https://chat.example/v1"},"subscription":{"api":"chatgpt"},"provider":{"api":"responses","base_url":"https://example.org/v1","api_key_env":"TEST_PROVIDER_KEY"}},
 "llm_profiles":{
 "basic":{"connection":"chat","model":"small","chat_parameters":{"temperature":0.2}},
 "fast":{"model":"shared","connection":"subscription","reasoning_effort":"low"},
 "smart":{"model":"shared","connection":"subscription","reasoning_effort":"high"},
 "custom":{"model":"other","connection":"provider","reasoning_effort":"medium"}
 }}`))
	if err != nil {
		t.Fatal(err)
	}
	profiles := newLLMProfiles(cfg)
	for name, effort := range map[string]string{"fast": "low", "smart": "high"} {
		c := profiles[name].LLM.(*llm.Client)
		if c.API != "chatgpt" || c.BaseURL != "https://api.openai.com/v1" || c.AccessToken == nil || c.APIKey != "" || c.Model != "shared" || c.ReasoningEffort != effort || cfg.LLMChatGPTAuthFile == "" {
			t.Errorf("invalid subscription client for %s", name)
		}
	}
	basic := profiles["basic"].LLM.(*llm.Client)
	if basic.API != "chat_completions" || basic.BaseURL != "https://chat.example/v1" || basic.AccessToken != nil || basic.APIKey != "" || basic.ChatParameters["temperature"] != 0.2 {
		t.Error("invalid chat client")
	}
	c := profiles["custom"].LLM.(*llm.Client)
	if c.API != "responses" || c.BaseURL != "https://example.org/v1" || c.APIKey != "example" || c.AccessToken != nil || c.ReasoningEffort != "medium" {
		t.Error("invalid provider client")
	}
}

func TestInvalidProfileConnections(t *testing.T) {
	for _, fields := range []string{
		`"llm_connections":{"a":{"api":"chatgpt","base_url":"https://example.org/v1"}}`,
		`"llm_connections":{"a":{"api":"chatgpt","api_key_env":"TEST_KEY"}}`,
		`"llm_connections":{"a":{"api":"unknown","base_url":"https://example.org"}}`,
		`"llm_connections":{"a":{"api":"responses"}}`,
		`"llm_profiles":{"p":{"connection":"missing","base_url":"https://example.org","model":"m"}}`,
		`"llm_profiles":{"p":{"base_url":"https://example.org","model":"m","reasoning_effort":"low"}}`,
		`"llm_connections":{"a":{"api":"chatgpt"}},"llm_profiles":{"p":{"connection":"a","model":"m","api_key_env":"TEST_KEY"}}`,
		`"llm_connections":{"a":{"api":"chatgpt"}},"llm_profiles":{"p":{"connection":"a","model":"m","reasoning_effort":"invalid"}}`,
		`"llm_connections":{"a":{"api":"chatgpt"}},"llm_profiles":{"p":{"connection":"a","model":"m","chat_parameters":{"temperature":1}}}`,
	} {
		if _, err := readConfig(configFile(t, "{"+fields+"}")); err == nil {
			t.Errorf("accepted %s", fields)
		}
	}
}

func TestNamedClassifierConfig(t *testing.T) {
	for _, s := range []string{
		`"classifier":{"llm_profile":"missing"}`,
		`"classifier":{"on_error":"llm","on_error_profile":"missing"}`,
		`"refusal":{"llm_profile":"missing"}`,
	} {
		if _, err := readConfig(configFile(t, `{"routing":{`+s+`}}`)); err == nil {
			t.Error(s)
		}
	}
}

func TestProfileFallbackValidation(t *testing.T) {
	for _, tc := range []struct {
		options string
		valid   bool
	}{
		{`"timeout_ms":12000,"fallback_profile":"fast"`, true},
		{`"timeout_ms":-1`, false}, {`"timeout_ms":90000`, false},
		{`"fallback_profile":"missing"`, false}, {`"fallback_profile":"smart"`, false},
		{`"fallback_profile":"cycle"`, false},
	} {
		cfg, err := readConfig(configFile(t, `{"llm_profiles":{"fast":{"base_url":"https://example.org","model":"a"},"cycle":{"base_url":"https://example.org","model":"b","fallback_profile":"smart"},"smart":{"base_url":"https://example.org","model":"c",`+tc.options+`}}}`))
		if (err == nil) != tc.valid {
			t.Fatal(tc.options, err)
		}
		if tc.valid && newLLMProfiles(cfg)["smart"].FallbackProfile != "fast" {
			t.Fatal("missing fallback")
		}
	}
}
