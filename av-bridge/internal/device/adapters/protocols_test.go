package adapters

import (
	"os"
	"regexp"
	"testing"
)

// The protocol list matches the cases in the factory's switch.
func TestKnownProtocolsMatchFactory(t *testing.T) {
	src, err := os.ReadFile("factory.go")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*case\s+"([a-z][a-z0-9_]*)":`).FindAllStringSubmatch(string(src), -1) {
		cases[m[1]] = true
	}
	if len(cases) == 0 {
		t.Fatal("no cases found in factory.go")
	}
	for p := range cases {
		if !KnownProtocol(p) {
			t.Errorf("factory accepts %q but KnownProtocol doesn't", p)
		}
	}
	for p := range protocols {
		if !cases[p] {
			t.Errorf("KnownProtocol has %q but the factory doesn't", p)
		}
	}
	if KnownProtocol("") || KnownProtocol("no_such") {
		t.Error("unknown protocols must not be known")
	}
}
