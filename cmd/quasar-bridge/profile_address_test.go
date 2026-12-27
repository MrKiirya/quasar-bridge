package main

import (
	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"testing"
)

func TestProfileAddresses(t *testing.T) {
	cfg, err := readConfig(configFile(t, `{"llm_profiles":{
 "fast":{"model":"a","base_url":"https://example.org","strip_prefixes":["спроси"]},
 "smart":{"model":"a","base_url":"https://example.org","strip_prefixes":["спроси у Смарта"]},
 "old":{"model":"b","base_url":"https://example.org","disabled":true,"strip_prefixes":["опус"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	e := bridge.Engine{LLMProfiles: newLLMProfiles(cfg), Addresses: cfg.profileAddresses()}
	if _, ok := e.LLMProfiles["old"]; ok {
		t.Fatal("disabled provider still loaded")
	}
	text := "Алиса, спроси у смарта, какая погода"
	d := e.Decide(bridge.WithConversation(t.Context()), text)
	if d.LLMProfile != "smart" || d.Route != "llm" {
		t.Fatal(d)
	}
	if name, question := e.Addresses.Match(text); name != "smart" || question != "какая погода" {
		t.Fatal(name, question)
	}
	for _, s := range []string{"опус, задача", "спросите у смарта", "спроси"} {
		if name, _ := e.Addresses.Match(s); name != "" {
			t.Error(s)
		}
	}
}
