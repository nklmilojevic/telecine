package main

import (
	"strings"
	"testing"
)

// The READY line lands in the sandbox's captured stdout and the run log:
// it names the control API and never the live API key.
func TestTheReadyLineHoldsNoAPIKey(t *testing.T) {
	const key = "seeded-api-key-7f3a"
	line, err := readyLine(SandboxState{ControlURL: "http://127.0.0.1:19090", APIKey: key, TelecineURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(line, key) {
		t.Fatalf("READY line %q holds the API key", line)
	}
	if line != `READY {"controlUrl":"http://127.0.0.1:19090"}` {
		t.Fatalf("READY line = %q", line)
	}
}
