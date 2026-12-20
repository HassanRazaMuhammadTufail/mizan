// Package config loads service configuration from environment variables.
//
// Secrets have no defaults. A secret can be given directly (FOO) or as the
// path of a file holding it (FOO_FILE), which is how compose and Kubernetes
// mount secrets. Loading collects every problem and reports them together,
// naming variables only: values are never put in an error.
package config

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Service is the configuration every Mizan service needs.
type Service struct {
	Name            string        // MIZAN_SERVICE: the identity written to mizan.service
	DatabaseURL     string        // DATABASE_URL or DATABASE_URL_FILE (secret)
	HTTPAddr        string        // HTTP_ADDR: health endpoints, default :8080
	ShutdownTimeout time.Duration // SHUTDOWN_TIMEOUT, default 20s
}

// Load reads the process environment.
func Load() (Service, error) {
	return LoadFrom(os.LookupEnv, os.ReadFile)
}

// LoadFrom reads configuration through the given lookup and file reader, so
// tests need no real environment.
func LoadFrom(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (Service, error) {
	l := NewLoader(lookup, readFile)
	s := Service{
		Name:            l.Required("MIZAN_SERVICE"),
		DatabaseURL:     l.Secret("DATABASE_URL"),
		HTTPAddr:        l.Optional("HTTP_ADDR", ":8080"),
		ShutdownTimeout: l.Duration("SHUTDOWN_TIMEOUT", 20*time.Second),
	}
	if err := l.Err(); err != nil {
		return Service{}, err
	}
	return s, nil
}

// Loader reads variables one at a time and remembers every failure.
// Services with extra settings use it directly alongside Service.
type Loader struct {
	lookup   func(string) (string, bool)
	readFile func(string) ([]byte, error)
	missing  []string
	invalid  []string
}

// NewLoader returns a Loader over the given sources.
func NewLoader(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) *Loader {
	return &Loader{lookup: lookup, readFile: readFile}
}

// Required returns the variable, recording it as missing when empty or unset.
func (l *Loader) Required(name string) string {
	v, ok := l.lookup(name)
	if !ok || strings.TrimSpace(v) == "" {
		l.missing = append(l.missing, name)
		return ""
	}
	return v
}

// Optional returns the variable, or def when empty or unset.
func (l *Loader) Optional(name, def string) string {
	if v, ok := l.lookup(name); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

// Duration parses a time.Duration variable, or returns def when unset.
func (l *Loader) Duration(name string, def time.Duration) time.Duration {
	v, ok := l.lookup(name)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		l.invalid = append(l.invalid, name+" (want a positive duration such as 20s)")
		return def
	}
	return d
}

// Secret returns a required secret from NAME or from the file named by
// NAME_FILE. Giving both is an error: it is ambiguous which one is live.
// File contents lose trailing whitespace, so `echo secret > file` works.
func (l *Loader) Secret(name string) string {
	direct, haveDirect := l.lookup(name)
	haveDirect = haveDirect && direct != ""
	path, haveFile := l.lookup(name + "_FILE")
	haveFile = haveFile && path != ""

	switch {
	case haveDirect && haveFile:
		l.invalid = append(l.invalid, name+" and "+name+"_FILE are both set; set one")
		return ""
	case haveDirect:
		return direct
	case haveFile:
		b, err := l.readFile(path)
		if err != nil {
			// The path is not secret and is what the operator needs to fix.
			l.invalid = append(l.invalid, fmt.Sprintf("%s_FILE (cannot read %q)", name, path))
			return ""
		}
		v := strings.TrimRight(string(b), "\r\n\t ")
		if v == "" {
			l.invalid = append(l.invalid, name+"_FILE (file is empty)")
		}
		return v
	default:
		l.missing = append(l.missing, name+" (or "+name+"_FILE)")
		return ""
	}
}

// Err reports all missing and invalid variables at once, or nil.
func (l *Loader) Err() error {
	if len(l.missing) == 0 && len(l.invalid) == 0 {
		return nil
	}
	var parts []string
	if len(l.missing) > 0 {
		m := append([]string(nil), l.missing...)
		sort.Strings(m)
		parts = append(parts, "missing: "+strings.Join(m, ", "))
	}
	if len(l.invalid) > 0 {
		i := append([]string(nil), l.invalid...)
		sort.Strings(i)
		parts = append(parts, "invalid: "+strings.Join(i, "; "))
	}
	return errors.New("config: " + strings.Join(parts, "; "))
}
