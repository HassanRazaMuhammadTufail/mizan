package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func src(env map[string]string, files map[string]string) (func(string) (string, bool), func(string) ([]byte, error)) {
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	read := func(p string) ([]byte, error) {
		if c, ok := files[p]; ok {
			return []byte(c), nil
		}
		return nil, errors.New("no such file")
	}
	return lookup, read
}

func TestLoadDefaultsAndDirectSecret(t *testing.T) {
	l, r := src(map[string]string{"MIZAN_SERVICE": "payments", "DATABASE_URL": "postgres://x"}, nil)
	s, err := LoadFrom(l, r)
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "payments" || s.DatabaseURL != "postgres://x" || s.HTTPAddr != ":8080" || s.ShutdownTimeout != 20*time.Second {
		t.Fatalf("unexpected config: %+v", s)
	}
}

func TestLoadSecretFromFileTrimsNewline(t *testing.T) {
	l, r := src(
		map[string]string{"MIZAN_SERVICE": "payments", "DATABASE_URL_FILE": "/run/secrets/db", "SHUTDOWN_TIMEOUT": "5s", "HTTP_ADDR": ":9000"},
		map[string]string{"/run/secrets/db": "value-from-file\n"},
	)
	s, err := LoadFrom(l, r)
	if err != nil {
		t.Fatal(err)
	}
	if s.DatabaseURL != "value-from-file" || s.ShutdownTimeout != 5*time.Second || s.HTTPAddr != ":9000" {
		t.Fatalf("unexpected config: %+v", s)
	}
}

func TestLoadNamesEveryMissingVariable(t *testing.T) {
	l, r := src(nil, nil)
	_, err := LoadFrom(l, r)
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"MIZAN_SERVICE", "DATABASE_URL", "DATABASE_URL_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestLoadRejectsBothDirectAndFile(t *testing.T) {
	l, r := src(map[string]string{"MIZAN_SERVICE": "a", "DATABASE_URL": "secret-value", "DATABASE_URL_FILE": "/f"}, map[string]string{"/f": "x"})
	_, err := LoadFrom(l, r)
	if err == nil || !strings.Contains(err.Error(), "both set") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadErrorsNeverContainSecretValues(t *testing.T) {
	l, r := src(map[string]string{"DATABASE_URL": "hunter2-marker", "SHUTDOWN_TIMEOUT": "soon"}, nil)
	_, err := LoadFrom(l, r)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error leaks a secret: %v", err)
	}
	if !strings.Contains(err.Error(), "SHUTDOWN_TIMEOUT") || !strings.Contains(err.Error(), "MIZAN_SERVICE") {
		t.Fatalf("error should report all problems: %v", err)
	}
}

func TestLoadUnreadableAndEmptySecretFile(t *testing.T) {
	l, r := src(map[string]string{"MIZAN_SERVICE": "a", "DATABASE_URL_FILE": "/nope"}, nil)
	if _, err := LoadFrom(l, r); err == nil || !strings.Contains(err.Error(), "DATABASE_URL_FILE") {
		t.Fatalf("got %v", err)
	}
	l, r = src(map[string]string{"MIZAN_SERVICE": "a", "DATABASE_URL_FILE": "/e"}, map[string]string{"/e": "\n"})
	if _, err := LoadFrom(l, r); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("got %v", err)
	}
}

func TestDurationRejectsNonPositive(t *testing.T) {
	l, r := src(map[string]string{"MIZAN_SERVICE": "a", "DATABASE_URL": "x", "SHUTDOWN_TIMEOUT": "-1s"}, nil)
	if _, err := LoadFrom(l, r); err == nil {
		t.Fatal("expected error")
	}
}

func TestLoadUsesProcessEnvironment(t *testing.T) {
	t.Setenv("MIZAN_SERVICE", "ledger")
	t.Setenv("DATABASE_URL", "postgres://x")
	s, err := Load()
	if err != nil || s.Name != "ledger" {
		t.Fatalf("got %+v, %v", s, err)
	}
}
