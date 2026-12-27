package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

type panelRouting struct {
	Classifier     string            `json:"classifier"`
	Descriptions   map[string]string `json:"descriptions"`
	OnError        string            `json:"on_error"`
	OnErrorProfile string            `json:"on_error_profile"`
	Refusal        string            `json:"refusal"`
	RefusalEnabled bool              `json:"refusal_enabled"`
	Conversation   bool              `json:"conversation"`
	Indicator      bool              `json:"indicator"`
}

type panelEdit struct {
	Routing    *panelRouting     `json:"routing,omitempty"`
	Color      *string           `json:"color,omitempty"`
	Revision   string            `json:"revision"`
	Name       string            `json:"name"`
	Connection *llmConnection    `json:"connection,omitempty"`
	Profile    *llmProfileConfig `json:"profile,omitempty"`
	Remove     string            `json:"remove,omitempty"`
}

// Bind panel credentials to the exact provider, even across manual config edits.
func providerKeyPath(path, name string, conn llmConnection) string {
	return fmt.Sprintf("%s.llm-%x.key", path, sha256.Sum256([]byte(name+"\x00"+conn.API+"\x00"+conn.BaseURL)))
}

func providerKey(path, name string, conn llmConnection) string {
	if conn.API == "chatgpt" {
		return ""
	}
	if conn.APIKeyEnv != "" {
		return os.Getenv(conn.APIKeyEnv)
	}
	if path == "" || name == "" {
		return ""
	}
	key, _ := os.ReadFile(providerKeyPath(path, name, conn))
	return string(key)
}

func (c *configurationControl) panelState(raw []byte, cfg config) map[string]any {
	connections := map[string]any{}
	profiles := map[string]any{}
	revision := sha256.New()
	revision.Write(raw)
	for _, name := range slices.Sorted(maps.Keys(cfg.LLMConnections)) {
		conn := cfg.LLMConnections[name]
		if info, err := os.Stat(providerKeyPath(c.path, name, conn)); err == nil {
			fmt.Fprintf(revision, "%q:%d", name, info.ModTime().UnixNano())
		}
		url := conn.BaseURL
		if strings.Contains(url, "?") {
			url = ""
		}
		key := providerKey(c.path, name, conn)
		connections[name] = map[string]any{"api": conn.API, "base_url": url, "has_key": key != "", "external": conn.APIKeyEnv != ""}
	}
	for name, p := range cfg.LLMProfiles {
		if p.Connection == "" {
			profiles[name] = map[string]bool{"legacy": true}
			continue
		}
		profiles[name] = map[string]any{
			"strip_prefixes": p.StripPrefixes, "timeout_ms": p.TimeoutMS, "fallback_profile": p.FallbackProfile,
			"disabled": p.Disabled, "connection": p.Connection, "model": p.Model, "reasoning_effort": p.ReasoningEffort, "system_prompt": p.SystemPrompt, "fallback_notice": p.FallbackNotice}
	}
	classifier, refusal := cfg.Routing.Classifier, cfg.Routing.Refusal
	routing := panelRouting{Classifier: classifier.LLMProfile, Descriptions: classifier.LLMProfiles, OnError: classifier.OnError, OnErrorProfile: classifier.OnErrorProfile, Refusal: refusal.LLMProfile, RefusalEnabled: refusal.Enabled, Conversation: cfg.LLMConversation, Indicator: cfg.RouteIndicator.Enabled}
	return map[string]any{"routing": routing, "colors": cfg.RouteIndicator.Colors, "revision": fmt.Sprintf("%x", revision.Sum(nil)), "connections": connections, "profiles": profiles}
}

func (c *configurationControl) registerLLM(register func(string, http.HandlerFunc), account *panelChatGPT) {
	for _, pattern := range []string{"GET /diagnostics/api/llm", "POST /diagnostics/api/llm", "POST /diagnostics/api/llm/key", "POST /diagnostics/api/llm/check"} {
		register(pattern, func(w http.ResponseWriter, r *http.Request) {
			var edit panelEdit
			var key string
			switch r.URL.Path {
			case "/diagnostics/api/llm/key":
				var body struct {
					Revision string  `json:"revision"`
					Name     string  `json:"name"`
					Key      *string `json:"key"`
				}
				if !readDiagnosticJSON(w, r, &body) {
					return
				}
				if body.Key == nil || strings.ContainsAny(*body.Key, "\r\n") {
					writeDiagnosticError(w, 400, "Некорректный ключ")
					return
				}
				edit.Name, edit.Revision, key = body.Name, body.Revision, *body.Key
			default:
				if r.Method == "POST" && !readDiagnosticJSON(w, r, &edit) {
					return
				}
			}
			c.mu.Lock()
			raw, err := os.ReadFile(c.path)
			cfg, parseErr := parseConfig(raw, false)
			if err != nil || parseErr != nil {
				c.mu.Unlock()
				writeDiagnosticError(w, 400, "Не удалось прочитать настройки")
				return
			}
			state := c.panelState(raw, cfg)
			if r.Method == "GET" {
				c.mu.Unlock()
				writeDiagnosticJSON(w, 200, state)
				return
			}
			if edit.Revision != state["revision"] || c.restartPending() {
				c.mu.Unlock()
				writeDiagnosticError(w, 409, "Обновите настройки и повторите")
				return
			}
			conn, exists := cfg.LLMConnections[edit.Name]
			switch r.URL.Path {
			case "/diagnostics/api/llm/check":
				if !exists {
					c.mu.Unlock()
					writeDiagnosticError(w, 400, "Подключение не найдено")
					return
				}
				client := newLLMClient(config{LLMAPI: conn.API, LLMBaseURL: conn.BaseURL, LLMChatGPTAuthFile: cfg.LLMChatGPTAuthFile}, providerKey(c.path, edit.Name, conn))
				c.mu.Unlock()
				ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
				defer cancel()
				if conn.API == "chatgpt" && account != nil {
					client.AccessToken = account.store.Token
					client.HTTP = account.store.HTTP
				}
				models, err := client.Models(ctx)
				if err != nil {
					writeDiagnosticError(w, 400, "Каталог недоступен. Проверьте адрес и авторизацию.")
					return
				}
				result := map[string]any{"count": len(models)}
				// Third-party catalogs can echo request headers. Expose only their count.
				if conn.API == "chatgpt" {
					result["models"] = models
				}
				writeDiagnosticJSON(w, 200, result)
				return
			case "/diagnostics/api/llm/key":
				if !exists || conn.API == "chatgpt" || conn.APIKeyEnv != "" {
					c.mu.Unlock()
					writeDiagnosticError(w, 400, "Ключ этого подключения управляется вне панели")
					return
				}
				err = writeConfiguration(providerKeyPath(c.path, edit.Name, conn), []byte(key), 0600)
				if err == nil {
					state = c.panelState(raw, cfg)
				}
			default:
				state, err = c.savePanelEdit(raw, cfg, edit)
			}
			c.mu.Unlock()
			if err != nil {
				writeDiagnosticError(w, 400, "Не удалось сохранить. Проверьте поля и ссылки в правилах.")
				return
			}
			writeDiagnosticJSON(w, 200, state)
		})
	}
}

func (c *configurationControl) savePanelEdit(raw []byte, cfg config, e panelEdit) (map[string]any, error) {
	invalid := errors.New("invalid panel edit")
	info, err := os.Lstat(c.path)
	if err != nil || !info.Mode().IsRegular() || (e.Routing == nil && strings.TrimSpace(e.Name) == "") || len(e.Name) > 128 || strings.ContainsRune(e.Name, 0) {
		return nil, invalid
	}
	if cfg.LLMConnections == nil {
		cfg.LLMConnections = llmConnections{}
	}
	if cfg.LLMProfiles == nil {
		cfg.LLMProfiles = llmProfiles{}
	}
	old, exists := cfg.LLMConnections[e.Name]
	p, hasProfile := cfg.LLMProfiles[e.Name]
	changes := map[string]any{}
	if e.Color != nil && e.Profile == nil {
		return nil, invalid
	}
	switch {
	case e.Routing != nil:
		if e.Name != "" || e.Profile != nil || e.Connection != nil || e.Remove != "" {
			return nil, invalid
		}
		r := e.Routing
		changes["routing.classifier.llm_profile"] = r.Classifier
		changes["routing.classifier.llm_profiles"] = r.Descriptions
		changes["routing.classifier.on_error"] = r.OnError
		changes["routing.classifier.on_error_profile"] = r.OnErrorProfile
		changes["routing.refusal.llm_profile"] = r.Refusal
		changes["routing.refusal.enabled"] = r.RefusalEnabled
		changes["llm_conversation"] = r.Conversation
		changes["route_indicator.enabled"] = r.Indicator
	case e.Connection != nil && e.Profile == nil && e.Remove == "":
		if exists || e.Connection.APIKeyEnv != "" || strings.Contains(e.Connection.BaseURL, "?") {
			return nil, invalid
		}
		cfg.LLMConnections[e.Name] = *e.Connection
		changes["llm_connections"] = cfg.LLMConnections
	case e.Profile != nil && e.Connection == nil && e.Remove == "":
		if e.Profile.Connection == "" || (hasProfile && p.Connection == "") || e.Profile.APIKeyEnv != "" || e.Profile.BaseURL != "" || e.Profile.ChatParameters != nil {
			return nil, invalid
		}
		e.Profile.ChatParameters = p.ChatParameters
		cfg.LLMProfiles[e.Name] = *e.Profile
		changes["llm_profiles"] = cfg.LLMProfiles
		if e.Color != nil {
			if cfg.RouteIndicator.Colors == nil {
				cfg.RouteIndicator.Colors = map[string]string{}
			}
			if *e.Color == "" {
				delete(cfg.RouteIndicator.Colors, "llm:"+e.Name)
			} else {
				cfg.RouteIndicator.Colors["llm:"+e.Name] = *e.Color
			}
			changes["route_indicator.colors"] = cfg.RouteIndicator.Colors
		}
	case e.Remove == "profile" && e.Profile == nil && e.Connection == nil && hasProfile && p.Connection != "":
		delete(cfg.LLMProfiles, e.Name)
		changes["llm_profiles"] = cfg.LLMProfiles
		delete(cfg.RouteIndicator.Colors, "llm:"+e.Name)
		changes["route_indicator.colors"] = cfg.RouteIndicator.Colors
	case e.Remove == "connection" && e.Profile == nil && e.Connection == nil && exists && providerKey(c.path, e.Name, old) == "" && old.APIKeyEnv == "":
		delete(cfg.LLMConnections, e.Name)
		changes["llm_connections"] = cfg.LLMConnections
	default:
		return nil, invalid
	}
	var doc map[string]jsontext.Value
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, invalid
	}
	for name, v := range changes {
		value, err := json.Marshal(v, json.Deterministic(true))
		if err != nil || setConfigValue(doc, name, value) != nil {
			return nil, invalid
		}
	}
	data, err := json.Marshal(doc, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil || len(data) > 1<<20 {
		return nil, invalid
	}
	data = append(data, '\n')
	next, err := parseConfig(data, false)
	if err != nil {
		return nil, invalid
	}
	current, err := os.ReadFile(c.path)
	if err != nil || !bytes.Equal(raw, current) {
		return nil, invalid
	}
	if writeConfiguration(c.path+".voice-backup", raw, 0600) != nil || writeConfiguration(c.path, data, info.Mode().Perm()&0600) != nil {
		return nil, invalid
	}
	return c.panelState(data, next), nil
}
