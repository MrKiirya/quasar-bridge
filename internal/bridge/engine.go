package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"github.com/skrashevich/quasar-bridge/internal/configvoice"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/playback"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/webaddress"
)

const defaultSystemPrompt = "Ты голосовой помощник пользователя. Отвечай по-русски, кратко и по существу, обычно до трёх предложений. Ответ будет прочитан вслух: без Markdown и служебных рассуждений. Выполняй внешние действия только доступными инструментами по явному запросу пользователя. Не заявляй о выполнении действий без успешного результата инструмента; если инструмента нет, прямо скажи об этом. Для Home Assistant есть отдельный обработчик умного дома."

type Completer interface {
	Complete(context.Context, []llm.Message, bool) (string, error)
}
type HomeHandler interface {
	Handle(context.Context, string) (string, error)
}
type PlaybackController interface {
	Active(context.Context) bool
	Control(context.Context, string) (string, error)
}
type MusicStarter interface {
	CanStartMusic(string) bool
	StartMusic(context.Context, string) (string, error)
}

// LLMProfile is an additional model that a routing rule can select. It answers
// independently using the selected client's capabilities.
type LLMProfile struct {
	LLM             Completer
	SystemPrompt    string // Empty keeps Engine.SystemPrompt.
	FallbackNotice  string
	FallbackProfile string
	Timeout         time.Duration
}

// A hung profile must leave the default model time to answer within the
// request's own deadline, and a hung default model time to say that it failed.
const (
	llmProfileTimeout = 45 * time.Second
	llmFailureReserve = 5 * time.Second
)

type llmFallbackKey struct{}

// withLLMFallback registers a callback for the moment a fallback model takes
// over from a failed profile.
func withLLMFallback(ctx context.Context, notify func(string)) context.Context {
	return context.WithValue(ctx, llmFallbackKey{}, notify)
}

type Engine struct {
	Addresses     ProfileAddresses
	Configuration bool
	Recovery      func(context.Context, string) (string, error)
	SystemPrompt  string
	Diagnostics   func(context.Context, bool) (string, error)
	AirPlay       AirPlayController
	LLM           Completer
	Assistant     Completer
	LLMProfiles   map[string]LLMProfile
	Home          HomeHandler
	Playback      PlaybackController
	Music         MusicStarter
	Dialogue      *dialogue.Store
	TTSMarkup     bool
	// StripPrefixes are model addresses removed only from outbound requests.
	// An empty list disables stripping.
	StripPrefixes []string
	dialogueOnce  sync.Once
	routing       atomic.Pointer[RoutingPolicy]
}

func (e *Engine) dialogue() *dialogue.Store {
	e.dialogueOnce.Do(func() {
		if e.Dialogue == nil {
			e.Dialogue = dialogue.New(dialogue.DefaultConfig())
		}
	})
	return e.Dialogue
}

// Prepare reserves this speaker's request before ASR/classification can finish late.
func (e *Engine) Prepare(ctx context.Context) context.Context {
	if ctx.Err() != nil {
		return ctx
	}
	ctx, _, _ = e.dialogue().Start(ctx)
	return ctx
}

func (e *Engine) Resolve(ctx context.Context, text string) (Resolution, error) {
	return e.ResolveDecision(ctx, text, e.Decide(ctx, text))
}
func (e *Engine) ResolveDecision(ctx context.Context, text string, decision RouteDecision) (Resolution, error) {
	route := decision.Route
	if decision.prepared {
		ctx = e.dialogue().Use(ctx, decision.ticket)
	} else {
		ctx = e.Prepare(ctx)
	}
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	if ctx.Err() != nil {
		return Resolution{Route: route}, ctx.Err()
	}

	if !e.dialogue().Current(ctx, ticket) {
		return Resolution{Route: route}, context.Canceled
	}
	if decision.Source == "dialogue_retry" {
		return e.retryQuestion(ctx, ticket)
	}
	if decision.Source == "dialogue_reset" {
		e.dialogue().ClearReplay(ctx, ticket)
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		return Resolution{Route: "llm", Answer: "Начинаем новый разговор."}, nil
	}
	if (route != "llm" && route != "home") || (snapshot.Route != "" && snapshot.Route != route) {
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		snapshot = dialogue.Snapshot{}
	}
	result := Resolution{Route: route}
	switch route {
	case "diagnostics":
		enabled, ok := configvoice.DiagnosticsCommand(text)
		if !ok || e.Diagnostics == nil {
			return result, errors.New("live diagnostics control is unavailable")
		}
		answer, err := e.Diagnostics(ctx, enabled)
		result.Answer = answer
		return result, err
	case "recovery":
		action := configvoice.RecoveryAction(text)
		if action == "" || e.Recovery == nil {
			return result, errors.New("emergency recovery is unavailable")
		}
		answer, err := e.Recovery(ctx, action)
		if err == nil {
			reply.SuppressListening(ctx)
		}
		result.Answer = answer
		return result, err
	case "airplay":
		if e.AirPlay == nil {
			return Resolution{Route: "yandex"}, nil
		}
		action := airPlayCommand(text)
		if decision.Source == "airplay_media" {
			controller, ok := e.AirPlay.(AirPlayMediaController)
			if !ok || !controller.Active(ctx) {
				return Resolution{Route: "yandex"}, nil
			}
			action = airPlayMediaCommand(text)
			if action == "" {
				return result, errors.New("unknown AirPlay media control")
			}
			answer, err := controller.ControlMedia(ctx, action)
			result.Answer = answer
			return result, err
		}
		if action == "" {
			return result, errors.New("unknown AirPlay control")
		}
		answer, err := e.AirPlay.Control(ctx, action)
		if err == nil && action == "start" {
			reply.SuppressListening(ctx)
		}
		result.Answer = answer
		return result, err
	case "music":
		if e.Music == nil {
			return result, errors.New("music playback is unavailable")
		}
		answer, err := e.Music.StartMusic(ctx, text)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "playback":
		if e.Playback == nil {
			return Resolution{Route: "yandex"}, nil
		}
		action := playback.Command(text)
		if action == "" {
			return result, errors.New("unknown playback control")
		}
		answer, err := e.Playback.Control(ctx, action)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "home":
		if e.Home == nil {
			return Resolution{Route: "yandex"}, nil
		}
		question := e.stripModelPrefix(text)
		var answer string
		var err error
		if contextual, ok := e.Home.(interface {
			HandleDialogue(context.Context, string, []llm.Message) (string, error)
		}); ok {
			answer, err = contextual.HandleDialogue(ctx, question, snapshot.Messages)
		} else {
			answer, err = e.Home.Handle(ctx, question)
		}
		if !e.dialogue().Current(ctx, ticket) || (err == nil && !e.dialogue().CommitRoute(ctx, ticket, "home", question, answer, false)) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "llm":
		return e.answerProfile(ctx, text, decision.LLMProfile)
	default:
		return Resolution{Route: "yandex"}, nil
	}
}
func notifyProfile(ctx context.Context, profile string) {
	if notify, ok := ctx.Value(llmFallbackKey{}).(func(string)); ok {
		notify(profile)
	}
}

func (e *Engine) Fallback(ctx context.Context, text string) (Resolution, error) {
	profile := e.policy().refusalProfile
	notifyProfile(ctx, profile)
	return e.answerProfile(ctx, text, profile)
}

// Only the model that answers commits the turn. An explicit chain stops at
// its final entry, without silently adding the main provider to the chain.
func (e *Engine) answerProfile(ctx context.Context, text, profile string) (Resolution, error) {
	current := profile
	var notice string
	for attempts := 0; ; attempts++ {
		r, err := e.answer(ctx, text, current)
		if err == nil {
			if notice != "" {
				r.Answer = notice + " " + r.Answer
				if r.speech != "" {
					r.speech = notice + " " + r.speech
				}
			}
			return r, nil
		}
		selected := e.LLMProfiles[current]
		if current == "" || selected.LLM == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || attempts >= len(e.LLMProfiles) {
			return r, err
		}
		next := selected.FallbackProfile
		if next == "" && (attempts > 0 || (e.LLM == nil && e.Assistant == nil)) {
			return r, err
		}
		slog.Warn("llm_profile_fallback", "profile", current, "next", next, "error", err)
		if next != "" || e.stripModelPrefix(text) != text {
			notice = strings.TrimSpace(selected.FallbackNotice)
			if next != "" && notice == "" {
				notice = "Отвечает резервная модель."
			}
		}
		notifyProfile(ctx, next)
		current = next
	}
}

// Bound each call without consuming the time reserved for the spoken reply.
func modelContext(ctx context.Context, profile string, timeout time.Duration) (context.Context, context.CancelFunc) {
	if profile != "" && timeout == 0 {
		timeout = llmProfileTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline) - llmFailureReserve
		if timeout == 0 || remaining < timeout {
			return context.WithDeadline(ctx, deadline.Add(-llmFailureReserve))
		}
	}
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}
func (e *Engine) answer(ctx context.Context, text, profile string) (Resolution, error) {
	if strings.Contains(strings.ToLower(text), "сайт") || webaddress.MusicRequest(text) {
		text = webaddress.Normalize(text)
	}
	r := Resolution{Route: "llm"}
	answerer, system := e.LLM, e.SystemPrompt
	if e.Assistant != nil {
		answerer = e.Assistant
	}
	if profile != "" {
		selected := e.LLMProfiles[profile]
		answerer = selected.LLM
		if strings.TrimSpace(selected.SystemPrompt) != "" {
			system = selected.SystemPrompt
		}
	}
	if answerer == nil {
		return r, errors.New("LLM is not configured")
	}
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	if strings.TrimSpace(system) == "" {
		system = defaultSystemPrompt
	}
	messages := []llm.Message{{Role: "system", Content: system + e.ttsInstructions()}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	messages = e.modelMessages(messages)
	private := snapshot.PrivateHistory
	call, cancel := modelContext(ctx, profile, e.LLMProfiles[profile].Timeout)
	defer cancel()
	var answer string
	var err error
	if contextual, ok := answerer.(interface {
		CompleteDialogue(context.Context, []llm.Message, bool) (string, bool, error)
	}); ok {
		answer, private, err = contextual.CompleteDialogue(call, messages, private)
	} else {
		answer, err = answerer.Complete(call, messages, false)
	}
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	if err != nil {
		r.Answer = answer
		return r, err
	}
	r.setModelAnswer(answer, e.TTSMarkup)
	if !e.dialogue().CommitProfile(ctx, ticket, profile, text, r.Answer, private) {
		return Resolution{Route: r.Route}, context.Canceled
	}
	return r, nil
}
func containsOne(text string, needles []string) bool {
	for _, s := range needles {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}
func (e *Engine) SetRouting(cfg RoutingConfig) error {
	p, err := CompileRouting(cfg)
	if err != nil {
		return err
	}
	e.routing.Store(p)
	return nil
}
func (e *Engine) policy() *RoutingPolicy {
	if p := e.routing.Load(); p != nil {
		return p
	}
	return builtInRouting
}

type RoutingStatus struct {
	Revision          string
	ActiveRules       int
	ClassifierEnabled bool
	DefaultRoute      string
}

func (e *Engine) RoutingStatus() RoutingStatus {
	p := e.policy()
	return RoutingStatus{Revision: p.revision, ActiveRules: len(p.rules), ClassifierEnabled: p.classifierEnabled, DefaultRoute: p.defaultRoute}
}
func (e *Engine) IsRefusal(text string) bool { return e.policy().isRefusal(text) }
func IsRefusal(text string) bool             { return builtInRouting.isRefusal(text) }

// DecideWithWakeWord supplies the same activation tag as a speaker session.
func (e *Engine) DecideWithWakeWord(ctx context.Context, text, word string) RouteDecision {
	if word != "" {
		ctx = context.WithValue(ctx, wakewordTagKey{}, stationWakewordTag(word))
	}
	return e.Decide(ctx, text)
}

func (e *Engine) Decide(ctx context.Context, text string) (decision RouteDecision) {
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	defer func() {
		// Choose the cloud path before Native can start local progress/TTS.
		if decision.Route == "home" && e.Home == nil {
			decision.Route = "yandex"
			decision.Source = "home_disabled"
		}
		decision.ticket = ticket
		decision.prepared = true
	}()
	awaitingHomeReply := snapshot.Route == "home" && e.dialogue().TakeHomeQuestion(ctx, ticket)
	p := e.policy()
	if configvoice.RecoveryAction(text) != "" {
		return RouteDecision{Route: "recovery", Source: "bridge_recovery"}
	}
	if _, ok := configvoice.DiagnosticsCommand(text); ok {
		return RouteDecision{Route: "diagnostics", Source: "bridge_diagnostics"}
	}
	if e.Configuration && configvoice.InConversation(text, snapshot.Messages) {
		return RouteDecision{Route: "llm", Source: "bridge_configuration"}
	}
	if e.AirPlay != nil && airPlayCommand(text) != "" {
		return RouteDecision{Route: "airplay", Source: "airplay"}
	}
	if isRetryCommand(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_retry"}
	}
	if dialogue.IsReset(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_reset"}
	}
	if controller, ok := e.AirPlay.(AirPlayMediaController); ok && airPlayMediaCommand(text) != "" && controller.Active(ctx) {
		return RouteDecision{Route: "airplay", Source: "airplay_media"}
	}
	if e.Playback != nil && playback.Command(text) != "" && e.Playback.Active(ctx) {
		return RouteDecision{Route: "playback", Source: "playback"}
	}
	if name, _ := e.Addresses.Match(text); name != "" {
		return RouteDecision{Route: "llm", LLMProfile: name, Source: "profile_address"}
	}
	wakewordTag, _ := ctx.Value(wakewordTagKey{}).(string)
	if d, ok := p.match(text, wakewordTag); ok {
		if d.Route == "llm" && e.Music != nil && e.Music.CanStartMusic(text) {
			d.Route = "music"
		}
		return d
	}
	if len(snapshot.Messages) > 0 && awaitingHomeReply {
		return RouteDecision{Route: snapshot.Route, Source: "dialogue"}
	}
	// Addressing Alice or a custom wake word again leaves the conversation.
	if Conversation(ctx) && wakewordTag == "" && !strings.HasPrefix(dialogue.Normalize(text), "алиса") {
		d := RouteDecision{Route: "llm", Source: "conversation", LLMProfile: snapshot.LLMProfile}
		if e.Music != nil && e.Music.CanStartMusic(text) {
			d.Route = "music"
		}
		return d
	}
	if len(snapshot.Messages) > 0 && dialogue.IsFollowup(text) {
		return RouteDecision{Route: snapshot.Route, Source: "dialogue", LLMProfile: snapshot.LLMProfile}
	}
	if !p.classifierEnabled {
		return RouteDecision{Route: p.defaultRoute, Source: "default"}
	}
	failed := RouteDecision{Route: p.classifier.OnError, LLMProfile: p.classifier.OnErrorProfile, Source: "classifier_error"}
	classifier := e.LLM
	if name := p.classifier.LLMProfile; name != "" {
		classifier = e.LLMProfiles[name].LLM
	}
	if classifier == nil {
		return failed
	}
	classCtx, cancel := context.WithTimeout(ctx, time.Duration(p.classifier.TimeoutMS)*time.Millisecond)
	defer cancel()
	messages := []llm.Message{{Role: "system", Content: p.classifier.prompt()}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	answer, err := classifier.Complete(classCtx, messages, true)
	if err != nil {
		return failed
	}
	var choice struct {
		Route      string `json:"route"`
		LLMProfile string `json:"llm_profile"`
	}
	if json.Unmarshal([]byte(answer), &choice) != nil || !directRoute(choice.Route) {
		return failed
	}
	decision = RouteDecision{Route: choice.Route, Source: "classifier"}
	if _, ok := p.classifier.LLMProfiles[choice.LLMProfile]; ok && choice.Route == "llm" {
		decision.LLMProfile = choice.LLMProfile
	} else if _, ok := p.classifier.LLMProfiles[p.classifier.LLMProfile]; ok && choice.Route == "llm" && choice.LLMProfile == "" {
		decision.LLMProfile = p.classifier.LLMProfile
	}
	return decision
}
