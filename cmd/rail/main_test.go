package main

import (
	"os"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
}

var tlsEnv = map[string]string{"TLS_CERT_FILE": "c", "TLS_KEY_FILE": "k", "TLS_CA_FILE": "ca"}

func with(extra map[string]string) map[string]string {
	m := map[string]string{}
	for k, v := range tlsEnv {
		m[k] = v
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

const participants = `[{"bic":"MIZNAEA0XXX","name":"payments","callback_url":"https://payments:8443/rail"}]`

func TestLoadConfig(t *testing.T) {
	fs := files(map[string]string{"p.json": participants})
	c, err := loadConfig([]string{"--seed", "42"}, env(with(map[string]string{"RAIL_PARTICIPANTS_FILE": "p.json"})), fs)
	if err != nil {
		t.Fatal(err)
	}
	if c.Seed != 42 || len(c.Participants) != 1 || c.ControlAddr != "127.0.0.1:8081" {
		t.Fatalf("config = %+v", c)
	}
}

func TestLoadConfigRefusals(t *testing.T) {
	fs := files(map[string]string{"p.json": participants, "bad.json": "{"})
	tests := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"no participants", with(nil), nil, "participants"},
		{"bad file", with(map[string]string{"RAIL_PARTICIPANTS_FILE": "bad.json"}), nil, "JSON array"},
		{"public control port", with(map[string]string{"RAIL_PARTICIPANTS_FILE": "p.json", "CONTROL_ADDR": "0.0.0.0:8081"}), nil, "loopback"},
		{"hostname control", with(map[string]string{"RAIL_PARTICIPANTS_FILE": "p.json", "CONTROL_ADDR": "example.com:8081"}), nil, "loopback"},
		{"bad seed", with(map[string]string{"RAIL_PARTICIPANTS_FILE": "p.json"}), []string{"--seed", "x"}, "seed"},
		{"no tls", map[string]string{"RAIL_PARTICIPANTS_FILE": "p.json"}, nil, "TLS_CERT_FILE"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(tc.args, env(tc.env), fs)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	load := func(endpoint string) (railConfig, error) {
		m := with(map[string]string{"RAIL_PARTICIPANTS_FILE": "p.json"})
		if endpoint != "" {
			m["TRACING_ENDPOINT"] = endpoint
		}
		return loadConfig(nil, env(m), files(map[string]string{"p.json": participants}))
	}
	c, err := load("")
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	if c, err = load("otel:4317"); err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	if _, err = load("http://otel"); err == nil || !strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}
