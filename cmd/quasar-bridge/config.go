package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/assistant"
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/chatgpt"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/indicator"
	"github.com/skrashevich/quasar-bridge/internal/journal"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

type progressConfig struct {
	Enabled    bool `json:"enabled"`
	AfterMS    int  `json:"after_ms"`
	IntervalMS int  `json:"interval_ms"`
}

type diagnosticsConfig struct {
	NetworkAccess bool `json:"network_access"`
	Port          int  `json:"port"`
}

const subscriptionBaseURL = "https://api.openai.com/v1"

type llmConnection struct {
	API       string `json:"api"`
	BaseURL   string `json:"base_url,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
}

type llmProfileConfig struct {
	Disabled        bool           `json:"disabled,omitzero"`
	StripPrefixes   []string       `json:"strip_prefixes,omitempty"`
	TimeoutMS       int            `json:"timeout_ms,omitempty"`
	FallbackProfile string         `json:"fallback_profile,omitempty"`
	Connection      string         `json:"connection,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	BaseURL         string         `json:"base_url,omitempty"`
	Model           string         `json:"model"`
	APIKeyEnv       string         `json:"api_key_env,omitempty"`
	SystemPrompt    string         `json:"system_prompt,omitempty"`
	FallbackNotice  string         `json:"fallback_notice,omitempty"`
	ChatParameters  map[string]any `json:"chat_parameters,omitempty"`
}

type llmConnections map[string]llmConnection
type llmProfiles map[string]llmProfileConfig

type config struct {
	AirPlay            airPlayConfig        `json:"airplay"`
	Diagnostics        diagnosticsConfig    `json:"diagnostics"`
	DialogueContext    dialogue.Config      `json:"dialogue_context"`
	LocalProgress      progressConfig       `json:"local_progress"`
	AssistantTools     assistant.Config     `json:"assistant_tools"`
	ConversationLog    journal.Config       `json:"conversation_log"`
	Listen             string               `json:"listen"`
	Upstream           string               `json:"upstream"`
	TLSCert            string               `json:"tls_cert"`
	TLSKey             string               `json:"tls_key"`
	AllowedIPs         []string             `json:"allowed_ips"`
	Mode               string               `json:"mode"`
	LLMBaseURL         string               `json:"llm_base_url"`
	LLMSystemPrompt    string               `json:"llm_system_prompt,omitempty"`
	LLMModel           string               `json:"llm_model"`
	LLMAPI             string               `json:"llm_api"`
	LLMChatGPTAuthFile string               `json:"llm_chatgpt_auth_file"`
	LLMReasoningEffort string               `json:"llm_reasoning_effort"`
	LLMMaxOutputTokens int                  `json:"llm_max_output_tokens"`
	LLMHostedTools     []string             `json:"llm_hosted_tools"`
	LLMChatParameters  map[string]any       `json:"llm_chat_parameters"`
	LLMStripPrefixes   []string             `json:"llm_strip_prefixes"`
	LLMConnections     llmConnections       `json:"llm_connections,omitempty"`
	LLMProfiles        llmProfiles          `json:"llm_profiles,omitempty"`
	LLMTTSMarkup       bool                 `json:"llm_tts_markup"`
	HomeWarmArea       string               `json:"home_warm_area"`
	ListenAfterReply   bool                 `json:"listen_after_reply"`
	LLMConversation    bool                 `json:"llm_conversation"`
	Routing            bridge.RoutingConfig `json:"routing"`
	RouteIndicator     indicator.Config     `json:"route_indicator"`
}

func readConfig(path string) (config, error) {
	return readConfigForCommand(path, false)
}

// Discovery and sign-in run before the installer has selected a model. Every
// other setting still receives the same validation as the running service.
func readConfigForCommand(path string, modelOptional bool) (config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return config{}, errors.New("cannot read configuration file")
	}
	return parseConfig(raw, modelOptional)
}

func parseConfig(raw []byte, modelOptional bool) (config, error) {
	cfg := config{Diagnostics: diagnosticsConfig{Port: 2704}, DialogueContext: dialogue.DefaultConfig(), Routing: bridge.DefaultRoutingConfig(), ConversationLog: journal.DefaultConfig(), AssistantTools: assistant.DefaultConfig(), LocalProgress: progressConfig{AfterMS: 2000, IntervalMS: 4000}, LLMAPI: "chat_completions", LLMMaxOutputTokens: 4096, ListenAfterReply: true, LLMStripPrefixes: bridge.DefaultStripPrefixes(), LLMTTSMarkup: true, RouteIndicator: indicator.DefaultConfig()}
	if json.Unmarshal(raw, &cfg, json.RejectUnknownMembers(true)) != nil {
		return cfg, errors.New("invalid configuration JSON")
	}
	for name, target := range map[string]*string{
		"QUASAR_LISTEN": &cfg.Listen, "QUASAR_UPSTREAM": &cfg.Upstream,
		"QUASAR_TLS_CERT": &cfg.TLSCert, "QUASAR_TLS_KEY": &cfg.TLSKey,
		"QUASAR_MODE": &cfg.Mode, "QUASAR_LLM_BASE_URL": &cfg.LLMBaseURL,
		"QUASAR_LLM_SYSTEM_PROMPT": &cfg.LLMSystemPrompt,
		"QUASAR_LLM_MODEL":         &cfg.LLMModel, "QUASAR_HOME_WARM_AREA": &cfg.HomeWarmArea,
		"QUASAR_LLM_API": &cfg.LLMAPI, "QUASAR_LLM_REASONING_EFFORT": &cfg.LLMReasoningEffort,
		"QUASAR_LLM_CHATGPT_AUTH_FILE": &cfg.LLMChatGPTAuthFile,
	} {
		if value, ok := os.LookupEnv(name); ok {
			*target = value
		}
	}
	if value, ok := os.LookupEnv("QUASAR_LLM_CHAT_PARAMETERS"); ok {
		// Replace the complete map: {} also clears parameters from config.json.
		cfg.LLMChatParameters = nil
		if !strings.HasPrefix(strings.TrimSpace(value), "{") || json.Unmarshal([]byte(value), &cfg.LLMChatParameters) != nil {
			return cfg, errors.New("QUASAR_LLM_CHAT_PARAMETERS must be a JSON object")
		}
	}
	if value, ok := os.LookupEnv("QUASAR_ALLOWED_IPS"); ok {
		cfg.AllowedIPs = nil
		for item := range strings.SplitSeq(value, ",") {
			if item = strings.TrimSpace(item); item != "" {
				cfg.AllowedIPs = append(cfg.AllowedIPs, item)
			}
		}
	}
	if len(cfg.AllowedIPs) == 0 {
		cfg.AllowedIPs = nil
	}
	if cfg.Listen == "" {
		cfg.Listen = "localhost:8443"
	}
	if cfg.Upstream == "" {
		cfg.Upstream = "wss://uniproxy.alice.yandex.net/uni.ws"
	}
	if cfg.Mode == "" {
		cfg.Mode = "observe"
	}
	if cfg.LLMAPI == "" {
		cfg.LLMAPI = "chat_completions"
	}
	if cfg.LLMAPI != "chat_completions" && cfg.LLMAPI != "responses" && cfg.LLMAPI != "chatgpt" {
		return cfg, errors.New("llm_api must be chat_completions, responses or chatgpt")
	}
	usesSubscription := cfg.LLMAPI == "chatgpt"
	for name, conn := range cfg.LLMConnections {
		if strings.TrimSpace(name) == "" {
			return cfg, errors.New("empty llm_connections name")
		}
		switch conn.API {
		case "chatgpt":
			if conn.APIKeyEnv != "" || (conn.BaseURL != "" && strings.TrimRight(conn.BaseURL, "/") != subscriptionBaseURL) {
				return cfg, fmt.Errorf("llm_connections %q: chatgpt requires the OpenAI endpoint and no API key", name)
			}
			conn.BaseURL = subscriptionBaseURL
			usesSubscription = true
		case "chat_completions", "responses":
			if !validEndpoint(conn.BaseURL, "http", "https") {
				return cfg, fmt.Errorf("llm_connections %q: invalid base_url", name)
			}
		default:
			return cfg, fmt.Errorf("llm_connections %q: unsupported api", name)
		}
		cfg.LLMConnections[name] = conn
	}
	if cfg.LLMAPI == "chatgpt" {
		if cfg.LLMBaseURL == "" {
			cfg.LLMBaseURL = subscriptionBaseURL
		}
		if strings.TrimRight(cfg.LLMBaseURL, "/") != subscriptionBaseURL {
			return cfg, errors.New("chatgpt requires llm_base_url https://api.openai.com/v1")
		}
	}
	if usesSubscription {
		if cfg.LLMChatGPTAuthFile == "" {
			path, err := chatgpt.DefaultPath()
			if err != nil {
				return cfg, err
			}
			cfg.LLMChatGPTAuthFile = path
		}
	}
	if len(cfg.LLMChatParameters) == 0 {
		cfg.LLMChatParameters = nil
	} else {
		if cfg.LLMAPI != "chat_completions" {
			return cfg, errors.New("llm_chat_parameters requires llm_api chat_completions")
		}
		if err := llm.ValidateChatParameters(cfg.LLMChatParameters); err != nil {
			return cfg, err
		}
	}
	if cfg.LLMMaxOutputTokens <= 0 {
		return cfg, errors.New("llm_max_output_tokens must be positive")
	}
	if cfg.LLMReasoningEffort != "" {
		if cfg.LLMAPI != "responses" && cfg.LLMAPI != "chatgpt" {
			return cfg, errors.New("llm_reasoning_effort requires llm_api responses or chatgpt")
		}
		if !validReasoningEffort(cfg.LLMReasoningEffort) {
			return cfg, errors.New("invalid llm_reasoning_effort")
		}
	}
	if len(cfg.LLMHostedTools) == 0 {
		cfg.LLMHostedTools = nil
	} else {
		if cfg.LLMAPI != "responses" && cfg.LLMAPI != "chatgpt" {
			return cfg, errors.New("llm_hosted_tools requires llm_api responses or chatgpt")
		}
		seen := make(map[string]bool, len(cfg.LLMHostedTools))
		for _, name := range cfg.LLMHostedTools {
			if cfg.LLMAPI == "chatgpt" && name != "web_search" {
				return cfg, errors.New("chatgpt llm_hosted_tools supports only web_search")
			}
			if name != "web_search" && name != "code_interpreter" {
				return cfg, errors.New("llm_hosted_tools supports web_search and code_interpreter")
			}
			if seen[name] {
				return cfg, errors.New("duplicate llm_hosted_tools entry")
			}
			seen[name] = true
		}
	}
	if _, _, err := net.SplitHostPort(cfg.Listen); err != nil {
		return cfg, errors.New("listen must include host and port")
	}
	if cfg.Mode != "observe" && cfg.Mode != "hybrid" {
		return cfg, errors.New("mode must be observe or hybrid")
	}
	if !validEndpoint(cfg.Upstream, "ws", "wss") {
		return cfg, errors.New("invalid upstream URL")
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return cfg, errors.New("TLS certificate and key must be set together")
	}
	for _, ip := range cfg.AllowedIPs {
		if _, err := netip.ParseAddr(ip); err != nil {
			return cfg, errors.New("allowed_ips must contain IP addresses")
		}
	}
	if cfg.LLMBaseURL != "" && !validEndpoint(cfg.LLMBaseURL, "http", "https") {
		return cfg, errors.New("invalid LLM URL")
	}
	if cfg.Mode == "hybrid" {
		if cfg.LLMBaseURL == "" || (!modelOptional && cfg.LLMModel == "") {
			return cfg, errors.New("hybrid mode requires LLM URL and model")
		}
		if endpoint := os.Getenv("QUASAR_HOME_MCP_URL"); endpoint != "" && !validEndpoint(endpoint, "http", "https") {
			return cfg, errors.New("invalid QUASAR_HOME_MCP_URL")
		}
	}
	if cfg.LocalProgress.AfterMS < 100 || cfg.LocalProgress.AfterMS > 10000 || cfg.LocalProgress.IntervalMS < 1000 || cfg.LocalProgress.IntervalMS > 10000 {
		return cfg, errors.New("invalid local_progress timing")
	}
	if cfg.Diagnostics.Port < 1 || cfg.Diagnostics.Port > 65535 {
		return cfg, errors.New("diagnostics.port must be in 1..65535")
	}
	if err := cfg.DialogueContext.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.AssistantTools.Validate(); err != nil {
		return cfg, err
	}
	if err := cfg.ConversationLog.Validate(); err != nil {
		return cfg, err
	}
	cfg.AirPlay.defaults()
	if _, err := cfg.AirPlay.receiverConfig(); err != nil {
		return cfg, err
	}
	if err := cfg.RouteIndicator.Validate(); err != nil {
		return cfg, err
	}
	if cfg.LLMConversation && !cfg.ListenAfterReply {
		return cfg, errors.New("llm_conversation requires listen_after_reply")
	}
	if _, err := bridge.CompileRouting(cfg.Routing); err != nil {
		return cfg, err
	}
	seenAddresses := map[string]bool{}
	for name, profile := range cfg.LLMProfiles {
		if !profile.Disabled {
			for _, prefix := range profile.StripPrefixes {
				key := strings.ToLower(strings.TrimSpace(prefix))
				if key == "" || seenAddresses[key] {
					return cfg, fmt.Errorf("llm_profiles %q needs a nonempty unique address", name)
				}
				seenAddresses[key] = true
			}
			if cfg.LLMProfiles[profile.FallbackProfile].Disabled {
				return cfg, fmt.Errorf("llm_profiles %q has disabled fallback", name)
			}
		}
		if profile.TimeoutMS < 0 || profile.TimeoutMS > 45000 {
			return cfg, fmt.Errorf("llm_profiles %q: timeout_ms must be 0..45000", name)
		}
		conn := cfg.profileConnection(profile)
		if profile.Connection != "" && (conn.API == "" || profile.BaseURL != "" || profile.APIKeyEnv != "") {
			return cfg, fmt.Errorf("llm_profiles %q needs a known connection without inline base_url or api_key_env", name)
		}
		if profile.ReasoningEffort != "" && (conn.API == "chat_completions" || !validReasoningEffort(profile.ReasoningEffort)) {
			return cfg, fmt.Errorf("llm_profiles %q: invalid reasoning_effort for this API", name)
		}
		if len(profile.ChatParameters) > 0 && conn.API != "chat_completions" {
			return cfg, fmt.Errorf("llm_profiles %q: chat_parameters requires chat_completions", name)
		}
		if strings.TrimSpace(name) == "" || strings.TrimSpace(profile.Model) == "" || !validEndpoint(conn.BaseURL, "http", "https") {
			return cfg, fmt.Errorf("llm_profiles %q requires a name, base_url and model", name)
		}
		if err := llm.ValidateChatParameters(profile.ChatParameters); err != nil {
			return cfg, fmt.Errorf("llm_profiles %q: %w", name, err)
		}
	}
	if err := cfg.LLMProfiles.validateFallbacks(); err != nil {
		return cfg, err
	}
	for _, name := range cfg.RouteIndicator.Profiles() {
		if _, ok := cfg.LLMProfiles[name]; !ok {
			return cfg, fmt.Errorf("route_indicator colors unknown llm_profile %q", name)
		}
	}
	for _, name := range []string{cfg.Routing.Classifier.LLMProfile, cfg.Routing.Classifier.OnErrorProfile, cfg.Routing.Refusal.LLMProfile} {
		if p, ok := cfg.LLMProfiles[name]; name != "" && (!ok || p.Disabled) {
			return cfg, fmt.Errorf("routing uses unknown or disabled llm_profile %q", name)
		}
	}
	for name := range cfg.Routing.Classifier.LLMProfiles {
		if p, ok := cfg.LLMProfiles[name]; !ok || p.Disabled {
			return cfg, fmt.Errorf("routing classifier uses unknown or disabled llm_profile %q", name)
		}
	}
	for _, rule := range cfg.Routing.Rules {
		if p, ok := cfg.LLMProfiles[rule.LLMProfile]; rule.LLMProfile != "" && (!ok || (!rule.Disabled && p.Disabled)) {
			return cfg, fmt.Errorf("routing rule %q uses unknown or disabled llm_profile %q", rule.Name, rule.LLMProfile)
		}
	}
	return cfg, nil
}
func validEndpoint(raw string, schemes ...string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	for _, scheme := range schemes {
		if u.Scheme == scheme {
			return true
		}
	}
	return false
}

func validReasoningEffort(effort string) bool {
	return slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, effort)
}

func (cfg config) profileConnection(p llmProfileConfig) llmConnection {
	if p.Connection != "" {
		return cfg.LLMConnections[p.Connection]
	}
	return llmConnection{API: "chat_completions", BaseURL: p.BaseURL, APIKeyEnv: p.APIKeyEnv}
}

func (profiles llmProfiles) validateFallbacks() error {
	// A nonempty marker identifies the walk that first visited a profile.
	visited := map[string]string{}
	for start := range profiles {
		for name := start; name != ""; name = profiles[name].FallbackProfile {
			if _, ok := profiles[name]; !ok {
				return fmt.Errorf("unknown fallback_profile %q", name)
			}
			if visited[name] == start {
				return fmt.Errorf("fallback_profile cycle at %q", name)
			}
			if visited[name] != "" {
				break
			}
			visited[name] = start
		}
	}
	return nil
}

func (cfg config) profileAddresses() bridge.ProfileAddresses {
	a := bridge.ProfileAddresses{}
	for name, p := range cfg.LLMProfiles {
		if !p.Disabled {
			for _, prefix := range p.StripPrefixes {
				a[strings.TrimSpace(prefix)] = name
			}
		}
	}
	return a
}
