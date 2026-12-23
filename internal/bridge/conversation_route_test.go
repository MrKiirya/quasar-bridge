package bridge

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stat "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/request_stat"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	eventsource "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/data/event_source"

	"github.com/skrashevich/quasar-bridge/internal/wire"
)

func TestDecideKeepsConversationAfterRules(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.Rules = []RoutingRule{{Name: "stop", Route: "yandex", Match: RoutingMatch{StartsWithAny: []string{"стоп"}}}}
	cfg.DefaultRoute = "yandex"
	e := &Engine{}
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		text, route, source string
		conversation        bool
		wake                string
	}{
		{"расскажи про марс", "yandex", "default", false, ""},
		{"расскажи про марс", "llm", "conversation", true, ""},
		{"стоп", "yandex", "rule", true, ""},
		{"Алиса, расскажи анекдот", "yandex", "default", true, ""},
		{"расскажи анекдот", "yandex", "default", true, "джарвис"},
	} {
		ctx := t.Context()
		if tc.conversation {
			ctx = WithConversation(ctx)
		}
		if tc.wake != "" {
			ctx = context.WithValue(ctx, wakewordTagKey{}, stationWakewordTag(tc.wake))
		}
		if got := e.Decide(ctx, tc.text); got.Route != tc.route || got.Source != tc.source {
			t.Errorf("%q conversation=%v: %+v", tc.text, tc.conversation, got)
		}
	}
}

// requestStat reports how the answer to a request played, as the speaker does when the request ends.
func requestStat(id string, finished, interrupted bool) []byte {
	ts := &stat.TRequestStat_TTimestamps{OnSoundPlayerBeginTime: new("120")}
	if finished {
		ts.OnSoundPlayerEndTime = new("4300")
	}
	if interrupted {
		ts.OnInterruptionPhraseSpottedTime = new("2100")
	}
	return aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "stat-" + id}, Event: &client.TClientMessage_TEvent_RequestStat{RequestStat: &stat.TRequestStat{RequestMessageId: id, Timestamps: ts}}}}})
}

func voiceRequest(id string) []byte {
	input := wire.Decode(soundInput(id), wire.ClientToServer).Client
	e := input.GetEvent()
	e.Event = &client.TClientMessage_TEvent_VoiceInput{VoiceInput: e.GetTextInput()}
	return aa(input)
}

func TestNativeKeepsConversationWhenSpeakerListensAfterLLMAnswer(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		keep, listen          bool
		firstRoute            string
		finished, interrupted bool
		text                  bool
		late                  bool
		want                  bool
	}{
		{name: "listen after answer", keep: true, listen: true, firstRoute: "llm", finished: true, want: true},
		{name: "disabled", listen: true, firstRoute: "llm", finished: true},
		{name: "no listen", keep: true, firstRoute: "llm", finished: true},
		{name: "yandex answer", keep: true, listen: true, firstRoute: "yandex", finished: true},
		{name: "interrupted", keep: true, listen: true, firstRoute: "llm", finished: true, interrupted: true},
		{name: "not played", keep: true, listen: true, firstRoute: "llm"},
		{name: "wake word later", keep: true, listen: true, firstRoute: "llm", finished: true, late: true},
		{name: "text", keep: true, listen: true, firstRoute: "llm", finished: true, text: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan bool, 2)
			calls := 0
			n, up, _ := soundSession(t, resolverFunc(func(ctx context.Context, _ string) (Resolution, error) {
				calls++
				got <- Conversation(ctx)
				if calls == 1 {
					return Resolution{Route: tc.firstRoute, Answer: "Ответ."}, nil
				}
				return Resolution{Route: "yandex"}, nil
			}))
			n.KeepConversation, n.ShouldListen = tc.keep, tc.listen
			send := func(b []byte) {
				t.Helper()
				if err := n.Client(t.Context(), websocket.MessageBinary, b); err != nil {
					t.Fatal(err)
				}
			}
			send(voiceRequest("first"))
			if <-got {
				t.Fatal("first request continues nothing")
			}
			// The answer is complete once it is sent to the cloud or synthesized.
			for {
				f := nextSoundFrame(t, up).Client.GetEvent()
				if f.GetTtsGenerate() != nil || f.GetContinueRequest() != nil {
					break
				}
			}
			send(requestStat("first", tc.finished, tc.interrupted))
			if tc.late {
				n.mu.Lock()
				n.played.at = n.played.at.Add(-2 * followGap)
				n.mu.Unlock()
			}
			if tc.text {
				send(soundInput("second"))
			} else {
				send(voiceRequest("second"))
			}
			select {
			case c := <-got:
				if c != tc.want {
					t.Fatalf("conversation=%v, want %v", c, tc.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("second request not routed")
			}
		})
	}
}

func TestNativeConversationIgnoresFirmwareActivationID(t *testing.T) {
	for _, tc := range []struct {
		name, id, wake string
	}{
		{name: "no ID"},
		{name: "firmware ID", id: "3f1c0c6e-6a0b-4b52-9a5e-2d3b7c1f9e10"},
		{name: "not a UUID", id: "activation-1"},
		{name: "custom wake word", id: stationWakewordTag("джарвис"), wake: stationWakewordTag("джарвис")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan string, 1)
			n, _, _ := soundSession(t, resolverFunc(func(ctx context.Context, _ string) (Resolution, error) {
				tag, _ := ctx.Value(wakewordTagKey{}).(string)
				got <- tag
				return Resolution{Route: "yandex"}, nil
			}))
			input := wire.Decode(voiceRequest("first"), wire.ClientToServer).Client
			if tc.id != "" {
				input.GetEvent().GetVoiceInput().EventSource = &eventsource.TEventSource{Id: new(tc.id)}
			}
			if err := n.Client(t.Context(), websocket.MessageBinary, aa(input)); err != nil {
				t.Fatal(err)
			}
			select {
			case tag := <-got:
				if tag != tc.wake {
					t.Fatalf("wake word tag %q, want %q", tag, tc.wake)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("request not routed")
			}
		})
	}
}

func TestArmConversationOnlyForSuccessfulNewestLLMAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		p          nativeRequest
		superseded bool
		listen     bool
		scheduled  bool
		want       bool
	}{
		{name: "llm", p: nativeRequest{route: "llm"}, listen: true, want: true},
		{name: "no listen", p: nativeRequest{route: "llm"}},
		{name: "home", p: nativeRequest{route: "home"}, listen: true},
		{name: "error answer", p: nativeRequest{route: "llm", failed: true}, listen: true},
		{name: "canceled", p: nativeRequest{route: "llm", canceled: true}, listen: true},
		{name: "newer request", p: nativeRequest{route: "llm"}, superseded: true, listen: true},
		{name: "streamed", p: nativeRequest{route: "llm", streaming: true}, listen: true, scheduled: true, want: true},
		{name: "streamed without scheduled listening", p: nativeRequest{route: "llm", streaming: true}, listen: true},
	} {
		tc.p.id = "a"
		n := &Native{listenTurn: &tc.p}
		if tc.superseded {
			n.listenTurn = &nativeRequest{id: "b"}
		}
		if tc.scheduled {
			n.stopListenAbort = func() bool { return true }
		}
		n.armConversation(&tc.p, tc.listen)
		if got := n.listening == "a"; got != tc.want {
			t.Errorf("%s: armed=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// A slow answer schedules listening once, in its start envelope. The request
// the speaker then opens continues the conversation; a revoked one does not.
func TestDeferredAnswerKeepsConversationWithOneListen(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(map[bool]string{false: "played", true: "revoked"}[revoked], func(t *testing.T) {
			release := make(chan struct{})
			got := make(chan bool, 2)
			n, up, down := soundSession(t, conversationProbe{release, got})
			n.KeepConversation = true
			n.ProgressAfter = time.Millisecond
			send := func(b []byte) {
				t.Helper()
				if err := n.Client(t.Context(), websocket.MessageBinary, b); err != nil {
					t.Fatal(err)
				}
			}
			nextTTS := func() string {
				t.Helper()
				for {
					if e := nextSoundFrame(t, up).Client.GetEvent(); e.GetTtsGenerate() != nil {
						return e.GetHeader().GetMessageId()
					}
				}
			}
			send(voiceRequest("first"))
			if <-got {
				t.Fatal("first request continues nothing")
			}
			feedSpeech(t, n, nextTTS(), 72, false)
			close(release)
			final := nextTTS()
			if revoked {
				send(cloudGateCancel("first"))
			} else {
				feedSpeech(t, n, final, 88, false)
			}
			envelopes, last := 0, 0
			for len(down) > 0 {
				e := (<-down).Server.GetEvent()
				if e.GetAliceResponse().GetVoiceResponse().GetShouldListen() {
					envelopes++
				}
				if d := e.GetDeferredAliceResponse(); d.GetBaseResponse().GetShouldListen() {
					if !d.GetIsLast() {
						t.Fatal("intermediate part asked to listen")
					}
					last++
				}
			}
			if envelopes != 1 || last != 1 {
				t.Fatalf("listen requested by %d envelopes and %d final parts", envelopes, last)
			}
			send(requestStat("first", true, false))
			send(voiceRequest("second"))
			select {
			case c := <-got:
				if c == revoked {
					t.Fatalf("conversation=%v", c)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("second request not routed")
			}
		})
	}
}

type conversationProbe struct {
	release <-chan struct{}
	got     chan<- bool
}

func (r conversationProbe) Decide(ctx context.Context, _ string) RouteDecision {
	r.got <- Conversation(ctx)
	return RouteDecision{Route: "llm"}
}

func (r conversationProbe) Resolve(ctx context.Context, text string) (Resolution, error) {
	return r.ResolveDecision(ctx, text, r.Decide(ctx, text))
}

func (r conversationProbe) ResolveDecision(ctx context.Context, _ string, _ RouteDecision) (Resolution, error) {
	select {
	case <-r.release:
		return Resolution{Route: "llm", Answer: "Ответ."}, nil
	case <-ctx.Done():
		return Resolution{}, ctx.Err()
	}
}
