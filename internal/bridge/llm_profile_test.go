package bridge

import (
	"context"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestLLMProfileOwnsItsConversation(t *testing.T) {
	var model, system, question string
	record := func(name string) Completer {
		return completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			model, system, question = name, m[0].Content, m[len(m)-1].Content
			return "Ответ.", nil
		})
	}
	cfg := DefaultRoutingConfig()
	cfg.DefaultRoute = "llm"
	cfg.Rules = []RoutingRule{
		{Name: "opus", Route: "llm", LLMProfile: "opus", Match: RoutingMatch{ContainsAny: []string{"спроси у опуса"}}},
		{Name: "bus", Route: "llm", Match: RoutingMatch{ContainsAny: []string{"автобус"}}},
	}
	e := &Engine{
		LLM: record("default"), SystemPrompt: "основной", StripPrefixes: []string{"спроси у опуса"},
		LLMProfiles: map[string]LLMProfile{"opus": {LLM: record("opus"), SystemPrompt: "умный"}},
	}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	ctx := dialogue.WithSpeaker(t.Context(), "speaker")
	for _, tc := range []struct {
		text, model, system, question string
		conversation                  bool
	}{
		{"почему небо голубое", "default", "основной", "почему небо голубое", false},
		{"Спроси у опуса, почему небо голубое", "opus", "умный", "почему небо голубое", false},
		{"а на закате", "opus", "умный", "а на закате", false},
		{"расскажи про марс", "opus", "умный", "расскажи про марс", true},
		{"когда автобус", "default", "основной", "когда автобус", true},
		{"расскажи про марс", "default", "основной", "расскажи про марс", true},
		{"спроси у опуса про луну", "opus", "умный", "про луну", false},
		{"расскажи про марс", "default", "основной", "расскажи про марс", false},
	} {
		request := ctx
		if tc.conversation {
			request = WithConversation(request)
		}
		if _, err := e.Resolve(request, tc.text); err != nil {
			t.Fatalf("%q: %v", tc.text, err)
		}
		if model != tc.model || system != tc.system || question != tc.question {
			t.Errorf("%q: model %q, system %q, question %q", tc.text, model, system, question)
		}
	}
}

func TestLLMProfileRequiresLLMRouteAndBackend(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{{Name: "opus", Route: "yandex", LLMProfile: "opus", Match: RoutingMatch{ContainsAny: []string{"опус"}}}}
	if _, err := CompileRouting(cfg); err == nil {
		t.Fatal("llm_profile accepted for route yandex")
	}
	calls := 0
	e := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) { calls++; return "Ответ.", nil })}
	if _, err := e.ResolveDecision(t.Context(), "вопрос", RouteDecision{Route: "llm", LLMProfile: "opus"}); err == nil || calls != 0 {
		t.Fatalf("missing profile: err=%v, default model calls=%d", err, calls)
	}
}
