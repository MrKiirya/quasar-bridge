package bridge

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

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

func TestNativeReportsLLMBeforeItsAnswer(t *testing.T) {
	for _, profile := range []string{"opus", ""} {
		t.Run("profile="+profile, func(t *testing.T) { testNativeReportsLLM(t, profile) })
	}
}

func testNativeReportsLLM(t *testing.T, profile string) {
	answer := make(chan struct{})
	cfg := DefaultRoutingConfig()
	cfg.DefaultRoute = "llm"
	cfg.Rules = []RoutingRule{{Name: "opus", Route: "llm", LLMProfile: profile, Match: RoutingMatch{Regex: "."}}}
	model := completionFunc(func(ctx context.Context, _ []llm.Message, _ bool) (string, error) {
		select {
		case <-answer:
		case <-ctx.Done():
		}
		return "Ответ.", ctx.Err()
	})
	e := &Engine{LLM: model, LLMProfiles: map[string]LLMProfile{"opus": {LLM: model}}}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n, _, _ := soundSession(t, e)
	events := make(chan string, 2)
	n.OnLLM = func(id, profile string) { events <- "llm " + id + " " + profile }
	n.OnRoute = func(id, route string) { events <- "route " + id + " " + route }
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceRequest("first")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"llm first " + profile, "route first llm"} {
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no %q", want)
		}
		if want != "route first llm" {
			close(answer)
		}
	}
}

func TestClassifierChoosesLLMProfile(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.Classifier.Prompt = "выбери"
	var prompt, answer string
	e := &Engine{LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
		prompt = m[0].Content
		return answer, nil
	})}
	for _, tc := range []struct {
		profiles               map[string]string
		answer, route, profile string
	}{
		{map[string]string{"opus": "сложные задачи"}, `{"route":"llm","llm_profile":"opus"}`, "llm", "opus"},
		{map[string]string{"opus": "сложные задачи"}, `{"route":"llm"}`, "llm", ""},
		{map[string]string{"opus": "сложные задачи"}, `{"route":"llm","llm_profile":"other"}`, "llm", ""},
		{map[string]string{"opus": "сложные задачи"}, `{"route":"yandex","llm_profile":"opus"}`, "yandex", ""},
		{nil, `{"route":"llm","llm_profile":"opus"}`, "llm", ""},
	} {
		cfg.Classifier.LLMProfiles, answer = tc.profiles, tc.answer
		if err := e.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
		if got := e.Decide(t.Context(), "вопрос"); got.Route != tc.route || got.LLMProfile != tc.profile || got.Source != "classifier" {
			t.Errorf("%s with %v: %+v", tc.answer, tc.profiles, got)
		}
		if offered := strings.Contains(prompt, `"llm_profile":"opus"} — сложные задачи`); offered != (tc.profiles != nil) || !strings.HasPrefix(prompt, "выбери") {
			t.Errorf("profiles %v: prompt %q", tc.profiles, prompt)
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

func TestSupersededRequestDoesNotReportLLM(t *testing.T) {
	decide := make(chan struct{})
	var once sync.Once
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	started := make(chan struct{})
	e := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		once.Do(func() { close(started) })
		<-decide
		return `{"route":"llm"}`, nil
	})}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n, _, _ := soundSession(t, e)
	reported := make(chan string, 2)
	n.OnLLM = func(id, _ string) { reported <- id }
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceRequest("first")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("classifier was not asked")
	}
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceRequest("second")); err != nil {
		t.Fatal(err)
	}
	close(decide)
	timeout := time.After(500 * time.Millisecond)
	var got []string
	for {
		select {
		case id := <-reported:
			got = append(got, id)
			continue
		case <-timeout:
		}
		break
	}
	if len(got) != 1 || got[0] != "second" {
		t.Fatalf("reported %v, want only the newest request", got)
	}
}
