package hashing_test

import (
	"strings"
	"testing"

	"github.com/arandu-io/hesape/hashing"
)

func TestMinLengthIsTwelveUntilConfigured(t *testing.T) {
	for _, unset := range []string{"", "   "} {
		t.Setenv(hashing.EnvMinLength, unset)
		if got := hashing.MinLength(); got != 12 {
			t.Fatalf("MinLength with %q = %d, want the default 12", unset, got)
		}
	}
	if hashing.MinPasswordLen != 12 {
		t.Fatalf("MinPasswordLen = %d: the default must stay 12 for whoever does not configure", hashing.MinPasswordLen)
	}
}

func TestMinLengthFollowsTheConfiguration(t *testing.T) {
	cases := map[string]int{
		"8":     8,
		" 10 ":  10,
		"16":    16,
		"128":   128,
		"7":     8,   // raised to the floor
		"0":     8,   // a zero is a value, not an absent setting
		"-3":    8,   // never below the floor
		"500":   128, // a minimum above the maximum would refuse every password
		"seven": 12,  // unreadable: the default, never weaker
		"8.5":   12,
	}
	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(hashing.EnvMinLength, raw)
			if got := hashing.MinLength(); got != want {
				t.Fatalf("MinLength with %q = %d, want %d", raw, got, want)
			}
		})
	}
}

func TestMakeFollowsTheConfiguredMinimum(t *testing.T) {
	t.Setenv(hashing.EnvMinLength, "8")

	if _, err := hashing.Make(strings.Repeat("a", 7)); err == nil {
		t.Fatal("Make accepted 7 characters with a minimum of 8")
	} else if !strings.Contains(err.Error(), "at least 8 characters") {
		t.Fatalf("error = %q, want it to name the configured 8", err)
	}
	hash, err := hashing.Make(strings.Repeat("a", 8))
	if err != nil {
		t.Fatalf("Make refused 8 characters with a minimum of 8: %v", err)
	}
	if err := hashing.Check(strings.Repeat("a", 8), hash); err != nil {
		t.Fatalf("Check: %v", err)
	}
}

func TestMakeCannotGoBelowTheFloor(t *testing.T) {
	t.Setenv(hashing.EnvMinLength, "3")
	if _, err := hashing.Make(strings.Repeat("a", 7)); err == nil {
		t.Fatal("Make accepted 7 characters although no setting lowers the minimum below 8")
	}
}

func TestMakeKeepsTwelveWhenNotConfigured(t *testing.T) {
	t.Setenv(hashing.EnvMinLength, "")
	if _, err := hashing.Make(strings.Repeat("a", 11)); err == nil {
		t.Fatal("Make accepted 11 characters with no configuration: the default is 12")
	}
	if _, err := hashing.Make(strings.Repeat("a", 12)); err != nil {
		t.Fatalf("Make refused 12 characters: %v", err)
	}
}

func TestMakeKeepsTheCeiling(t *testing.T) {
	t.Setenv(hashing.EnvMinLength, "999")
	if _, err := hashing.Make(strings.Repeat("a", hashing.MaxPasswordLen)); err != nil {
		t.Fatalf("Make refused %d characters, the ceiling, under an oversized minimum: %v", hashing.MaxPasswordLen, err)
	}
	if _, err := hashing.Make(strings.Repeat("a", hashing.MaxPasswordLen+1)); err == nil {
		t.Fatal("Make accepted a password above the maximum")
	}
}

func TestValidateConfig(t *testing.T) {
	ok := []string{"", "8", "12", "128"}
	for _, raw := range ok {
		t.Setenv(hashing.EnvMinLength, raw)
		if err := hashing.ValidateConfig(); err != nil {
			t.Fatalf("ValidateConfig with %q: %v", raw, err)
		}
	}
	for _, raw := range []string{"7", "0", "129", "abc", "8.5"} {
		t.Setenv(hashing.EnvMinLength, raw)
		err := hashing.ValidateConfig()
		if err == nil {
			t.Fatalf("ValidateConfig accepted %q", raw)
		}
		if !strings.Contains(err.Error(), hashing.EnvMinLength) {
			t.Fatalf("error %q does not name the variable", err)
		}
	}
}
