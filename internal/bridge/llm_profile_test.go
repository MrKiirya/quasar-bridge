package bridge

import (
	"context"
	"errors"
	"strings"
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

func TestFailedLLMProfileFallsBackToDefaultModel(t *testing.T) {
	opusErr, defaultErr := errors.New("LLM returned HTTP 503"), error(nil)
	var system, question string
	var opusCalls, defaultCalls, notified int
	e := &Engine{
		LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			defaultCalls++
			system, question = m[0].Content, m[len(m)-1].Content
			return "Ответ.", defaultErr
		}),
		SystemPrompt: "основной", StripPrefixes: []string{"спроси у опуса"},
		LLMProfiles: map[string]LLMProfile{"opus": {
			LLM:          completionFunc(func(context.Context, []llm.Message, bool) (string, error) { opusCalls++; return "", opusErr }),
			SystemPrompt: "умный", FallbackNotice: "Опус сейчас недоступен.",
		}},
	}
	opus := RouteDecision{Route: "llm", LLMProfile: "opus"}
	ctx := withLLMFallback(dialogue.WithSpeaker(t.Context(), "speaker"), func() { notified++ })
	for _, tc := range []struct{ text, question, answer string }{
		{"спроси у опуса, почему небо голубое", "почему небо голубое", "Опус сейчас недоступен. Ответ."},
		{"сравни варианты", "сравни варианты", "Ответ."},
	} {
		r, err := e.ResolveDecision(ctx, tc.text, opus)
		if err != nil || r.Route != "llm" || r.Answer != tc.answer || system != "основной" || question != tc.question {
			t.Errorf("%q: %+v, err=%v, system %q, question %q", tc.text, r, err, system, question)
		}
	}
	if opusCalls != 2 || defaultCalls != 2 || notified != 2 {
		t.Fatalf("opus %d, default %d, notified %d", opusCalls, defaultCalls, notified)
	}
	if got := e.Decide(ctx, "а на закате"); got.Route != "llm" || got.LLMProfile != "" {
		t.Errorf("follow-up went to %+v", got)
	}

	defaultErr = errors.New("LLM returned HTTP 500")
	if _, err := e.ResolveDecision(ctx, "спроси у опуса про луну", opus); !errors.Is(err, defaultErr) {
		t.Errorf("both failed: err=%v", err)
	}
	defaultCalls, opusErr = 0, context.Canceled
	if _, err := e.ResolveDecision(ctx, "спроси у опуса про марс", opus); !errors.Is(err, context.Canceled) || defaultCalls != 0 {
		t.Errorf("canceled: err=%v, default calls %d", err, defaultCalls)
	}
}

func TestNativeReportsFallbackModel(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{{Name: "opus", Route: "llm", LLMProfile: "opus", Match: RoutingMatch{Regex: "."}}}
	e := &Engine{
		LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) { return "Ответ.", nil }),
		LLMProfiles: map[string]LLMProfile{"opus": {LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
			return "", errors.New("LLM returned HTTP 503")
		})}},
	}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n, _, _ := soundSession(t, e)
	events := make(chan string, 3)
	n.OnLLM = func(_, profile string) { events <- "llm " + profile }
	n.OnRoute = func(_, route string) { events <- "route " + route }
	if err := n.Client(t.Context(), websocket.MessageBinary, voiceRequest("first")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"llm opus", "llm ", "route llm"} {
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no %q", want)
		}
	}
}
