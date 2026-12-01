package hashing

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// EnvMinLength is the environment variable that sets the shortest password
// [Make] accepts. It is the same name the application's own configuration reads
// to build its sign-up checklist, so the checklist a person ticks and the floor
// the hash enforces come from one setting.
const EnvMinLength = "AUTH_PASSWORD_MIN_LENGTH"

// PasswordFloor is the shortest minimum a deployment may configure. A value
// below it is raised to it: no setting makes the framework store a password
// shorter than this.
const PasswordFloor = 8

// MinLength is the shortest password [Make] accepts, counted in characters.
//
// It is read from [EnvMinLength] on every call, so it is whatever the
// environment holds once the application has loaded its .env, and a test that
// sets the variable sees it at once. Reading is a map lookup next to an argon2
// hash that takes tens of milliseconds, so nothing is cached and there is no
// state to reset.
//
//   - Unset, empty, or not a whole number: [MinPasswordLen], the default of 12.
//     A setting nobody could read never weakens the policy. [ValidateConfig]
//     reports it, for a boot that should stop instead.
//   - Below [PasswordFloor]: [PasswordFloor].
//   - Above [MaxPasswordLen]: [MaxPasswordLen], because a minimum above the
//     maximum would refuse every password.
func MinLength() int {
	n, set, err := configuredMinLength()
	if err != nil || !set {
		return MinPasswordLen
	}
	return min(max(n, PasswordFloor), MaxPasswordLen)
}

// ValidateConfig reports a [EnvMinLength] that [MinLength] would have to
// correct: one that is not a whole number, or that lies outside [PasswordFloor]
// to [MaxPasswordLen]. An unset variable is valid, and means the default.
//
// MinLength corrects such a value rather than failing, because it runs on the
// path of a sign-up and an error there would be a password nobody can set. An
// application calls this once at boot, where a misconfiguration is a process
// that should not start.
func ValidateConfig() error {
	n, set, err := configuredMinLength()
	if err != nil {
		return err
	}
	if set && (n < PasswordFloor || n > MaxPasswordLen) {
		return fmt.Errorf("hashing: %s is %d, and the minimum password length is %d to %d characters",
			EnvMinLength, n, PasswordFloor, MaxPasswordLen)
	}
	return nil
}

// configuredMinLength reads the variable. set is false when it is unset or
// empty; the error is a value that is not a whole number.
func configuredMinLength() (n int, set bool, err error) {
	raw := strings.TrimSpace(os.Getenv(EnvMinLength))
	if raw == "" {
		return 0, false, nil
	}
	n, err = strconv.Atoi(raw)
	if err != nil {
		return 0, true, fmt.Errorf("hashing: %s is %q, and it must be a whole number of characters", EnvMinLength, raw)
	}
	return n, true, nil
}
