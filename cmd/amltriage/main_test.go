package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
)

// placeholder is not a credential; nothing here calls the network.
const placeholder = "placeholder-key-for-tests" //nolint:gosec // not a credential

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func files(kv map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := kv[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("no such file")
	}
}

func TestRefusesToStartWithoutKey(t *testing.T) {
	_, err := loadTriageConfig(env(map[string]string{}), files(nil))
	if err == nil || !strings.Contains(err.Error(), "DEEPSEEK_API_KEY") {
		t.Fatalf("started without a key: %v", err)
	}
	_, err = loadTriageConfig(env(map[string]string{"TRIAGE_MODEL": "deepseek", "DEEPSEEK_API_KEY_FILE": "/run/secrets/none"}), files(nil))
	if err == nil {
		t.Fatal("started with an unreadable key file")
	}
	_, err = loadTriageConfig(env(map[string]string{"TRIAGE_MODEL": "openai"}), files(nil))
	if err == nil || !strings.Contains(err.Error(), "TRIAGE_MODEL") {
		t.Fatalf("unknown provider accepted: %v", err)
	}
}

func TestFakeNeedsNoKey(t *testing.T) {
	c, err := loadTriageConfig(env(map[string]string{"TRIAGE_MODEL": "fake"}), files(nil))
	if err != nil || c.APIKey != "" {
		t.Fatalf("%+v %v", c, err)
	}
	m, err := model(c)
	if err != nil || m.Name() != "fake" {
		t.Fatalf("%v %v", m, err)
	}
	if c.Batch != 20 || c.Retries != 2 || c.DailyCalls != 500 || c.DailyTokens != 2_000_000 || c.Interval != 30*time.Second ||
		c.CallTimeout != 30*time.Second || c.BreakerFailures != 5 || c.BreakerCooldown != 2*time.Minute || c.MaxTokens != 1024 {
		t.Fatalf("defaults %+v", c)
	}
}

func TestKeyFromFileIsNeverPrinted(t *testing.T) {
	c, err := loadTriageConfig(env(map[string]string{"DEEPSEEK_API_KEY_FILE": "/run/secrets/deepseek"}),
		files(map[string]string{"/run/secrets/deepseek": placeholder + "\n"}))
	if err != nil || string(c.APIKey) != placeholder {
		t.Fatalf("%v", err)
	}
	for _, s := range []string{fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprint(c.APIKey)} {
		if strings.Contains(s, placeholder) {
			t.Fatalf("key printed: %s", s)
		}
	}
	m, err := model(c)
	if err != nil || m.Name() != "deepseek/"+triage.DeepSeekModel || strings.Contains(fmt.Sprint(m), placeholder) {
		t.Fatalf("%v %v", m, err)
	}
	// Both forms set is refused, as for every secret.
	_, err = loadTriageConfig(env(map[string]string{"DEEPSEEK_API_KEY": "x", "DEEPSEEK_API_KEY_FILE": "/run/secrets/deepseek"}),
		files(map[string]string{"/run/secrets/deepseek": placeholder}))
	if err == nil || strings.Contains(err.Error(), placeholder) {
		t.Fatalf("both set: %v", err)
	}
}

func TestConfigRefuses(t *testing.T) {
	for name, kv := range map[string]map[string]string{
		"TRIAGE_BATCH":        {"TRIAGE_BATCH": "0"},
		"TRIAGE_DAILY_CALLS":  {"TRIAGE_DAILY_CALLS": "0"},
		"TRIAGE_DAILY_TOKENS": {"TRIAGE_DAILY_TOKENS": "-1"},
		"TRIAGE_RETRIES":      {"TRIAGE_RETRIES": "9"},
		"TRIAGE_INTERVAL":     {"TRIAGE_INTERVAL": "soon"},
		"LOG_LEVEL":           {"LOG_LEVEL": "loud"},
	} {
		kv["TRIAGE_MODEL"] = "fake"
		if _, err := loadTriageConfig(env(kv), files(nil)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A plain-http base URL is refused when the adapter is built.
	c, err := loadTriageConfig(env(map[string]string{"DEEPSEEK_API_KEY": placeholder, "DEEPSEEK_BASE_URL": "http://example.test"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := model(c); err == nil {
		t.Fatal("http base URL accepted")
	}
}
