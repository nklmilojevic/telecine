package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestParseImportBazarrOptionsValidation(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "no source", args: nil, wantErr: true},
		{name: "conflicting backup and url", args: []string{"--backup", "a.zip", "--url", "http://bazarr:6767", "--api-key", "k"}, wantErr: true},
		{name: "conflicting backup and from-db", args: []string{"--backup", "a.zip", "--from-db", "bazarr.db"}, wantErr: true},
		{name: "url without api-key", args: []string{"--url", "http://bazarr:6767"}, wantErr: true},
		{name: "api-key without url", args: []string{"--backup", "a.zip", "--api-key", "k"}, wantErr: true},
		{name: "valid backup", args: []string{"--backup", "a.zip", "--dry-run"}, wantErr: false},
		{name: "valid local pair", args: []string{"--from-db", "bazarr.db", "--config-yaml", "config.yaml"}, wantErr: false},
		{name: "valid live url", args: []string{"--url", "http://bazarr:6767", "--api-key", "secret"}, wantErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			_, err := parseImportBazarrOptions(tc.args, &stderr)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.args)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for args %v: %v", tc.args, err)
			}
		})
	}

	t.Run("positional arg error never leaks api key", func(t *testing.T) {
		var stderr bytes.Buffer
		secret := "super-secret-bazarr-token-999"
		_, err := parseImportBazarrOptions([]string{"stray-arg", "--api-key", secret}, &stderr)
		if err == nil {
			t.Fatal("expected error for stray positional argument")
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("secret leaked in error=%q stderr=%q", err.Error(), stderr.String())
		}
	})

	t.Run("api-key-stdin reads key and validates conflicts", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, err := parseImportBazarrOptionsWithInput(
			[]string{"--url", "http://bazarr:6767", "--api-key-stdin"},
			strings.NewReader("stdin-secret-key\n"),
			&stderr,
		)
		if err != nil {
			t.Fatalf("expected valid --api-key-stdin, got %v", err)
		}
		if opts.fromAPIKey != "stdin-secret-key" {
			t.Fatalf("expected trimmed stdin key, got %q", opts.fromAPIKey)
		}

		// Conflict with --api-key
		if _, err := parseImportBazarrOptionsWithInput(
			[]string{"--url", "http://bazarr:6767", "--api-key", "a", "--api-key-stdin"},
			strings.NewReader("b\n"),
			&stderr,
		); err == nil {
			t.Fatal("expected error when both --api-key and --api-key-stdin are set")
		}

		// Without --url
		if _, err := parseImportBazarrOptionsWithInput(
			[]string{"--backup", "a.zip", "--api-key-stdin"},
			strings.NewReader("b\n"),
			&stderr,
		); err == nil {
			t.Fatal("expected error when --api-key-stdin is used without --url")
		}

		// Empty stdin
		if _, err := parseImportBazarrOptionsWithInput(
			[]string{"--url", "http://bazarr:6767", "--api-key-stdin"},
			strings.NewReader("   \n"),
			&stderr,
		); err == nil {
			t.Fatal("expected error when stdin API key is empty")
		}
	})
}
