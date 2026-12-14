package synchronization

import (
	"slices"
	"testing"
)

// TestConfigurationRemotePrologue tests validation, comparison, and merging of
// remote prologues, which may be specified on an endpoint-specific basis.
func TestConfigurationRemotePrologue(t *testing.T) {
	// Verify validation.
	for _, endpointSpecific := range []bool{false, true} {
		if err := (&Configuration{RemotePrologue: "~/prologue.sh"}).EnsureValid(endpointSpecific); err != nil {
			t.Errorf("valid remote prologue rejected (endpoint-specific: %t): %v", endpointSpecific, err)
		}
		if (&Configuration{RemotePrologue: "prologue\x00.sh"}).EnsureValid(endpointSpecific) == nil {
			t.Errorf("remote prologue with null byte accepted (endpoint-specific: %t)", endpointSpecific)
		}
	}

	// Verify comparison.
	if (&Configuration{RemotePrologue: "a.sh"}).Equal(&Configuration{RemotePrologue: "b.sh"}) {
		t.Error("remote prologue difference not detected")
	}

	// Verify that higher-priority prologues take precedence.
	lower, higher := &Configuration{RemotePrologue: "lower.sh"}, &Configuration{RemotePrologue: "higher.sh"}
	if merged := MergeConfigurations(lower, higher); merged.RemotePrologue != "higher.sh" {
		t.Error("higher-priority remote prologue not used:", merged.RemotePrologue)
	} else if merged = MergeConfigurations(lower, &Configuration{}); merged.RemotePrologue != "lower.sh" {
		t.Error("lower-priority remote prologue not inherited:", merged.RemotePrologue)
	}
}

// TestConfigurationGitMode tests validation, comparison, and merging of Git
// modes, which can't be specified on an endpoint-specific basis.
func TestConfigurationGitMode(t *testing.T) {
	// Verify validation.
	for _, mode := range []GitMode{
		GitMode_GitModeDefault,
		GitMode_GitModeDisabled,
		GitMode_GitModeEnabled,
	} {
		if err := (&Configuration{GitMode: mode}).EnsureValid(false); err != nil {
			t.Errorf("valid Git mode (%s) rejected: %v", mode, err)
		}
		if err := (&Configuration{GitMode: mode}).EnsureValid(true); mode.IsDefault() && err != nil {
			t.Errorf("default Git mode rejected for endpoint-specific configuration: %v", err)
		} else if !mode.IsDefault() && err == nil {
			t.Errorf("Git mode (%s) accepted for endpoint-specific configuration", mode)
		}
	}
	if (&Configuration{GitMode: GitMode_GitModeEnabled + 1}).EnsureValid(false) == nil {
		t.Error("unsupported Git mode accepted")
	}

	// Verify comparison.
	if (&Configuration{GitMode: GitMode_GitModeEnabled}).Equal(&Configuration{}) {
		t.Error("Git mode difference not detected")
	} else if (&Configuration{GitMode: GitMode_GitModeEnabled}).Equal(&Configuration{GitMode: GitMode_GitModeDisabled}) {
		t.Error("Git mode difference not detected")
	} else if !(&Configuration{GitMode: GitMode_GitModeEnabled}).Equal(&Configuration{GitMode: GitMode_GitModeEnabled}) {
		t.Error("identical Git modes not equal")
	}

	// Verify that higher-priority modes take precedence and that unspecified
	// modes are inherited.
	lower, higher := &Configuration{GitMode: GitMode_GitModeEnabled}, &Configuration{GitMode: GitMode_GitModeDisabled}
	if merged := MergeConfigurations(lower, higher); merged.GitMode != GitMode_GitModeDisabled {
		t.Error("higher-priority Git mode not used:", merged.GitMode)
	} else if merged = MergeConfigurations(lower, &Configuration{}); merged.GitMode != GitMode_GitModeEnabled {
		t.Error("lower-priority Git mode not inherited:", merged.GitMode)
	} else if merged = MergeConfigurations(&Configuration{}, &Configuration{}); !merged.GitMode.IsDefault() {
		t.Error("unspecified Git modes not merged to the default:", merged.GitMode)
	}
}

// TestConfigurationBranchIgnores tests validation, comparison, and merging of
// branch ignore patterns, which can't be specified on an endpoint-specific
// basis.
func TestConfigurationBranchIgnores(t *testing.T) {
	// Verify validation. The patterns don't require Git mode.
	local, main := &Configuration{BranchIgnores: []string{"local/*"}}, &Configuration{BranchIgnores: []string{"!local/main"}}
	if err := local.EnsureValid(false); err != nil {
		t.Error("valid branch ignore rejected:", err)
	}
	if local.EnsureValid(true) == nil {
		t.Error("branch ignore accepted for endpoint-specific configuration")
	}
	if (&Configuration{BranchIgnores: []string{"local/"}}).EnsureValid(false) == nil {
		t.Error("invalid branch ignore accepted")
	}

	// Verify comparison.
	if local.Equal(main) || local.Equal(&Configuration{}) {
		t.Error("branch ignore difference not detected")
	} else if !local.Equal(&Configuration{BranchIgnores: []string{"local/*"}}) {
		t.Error("identical branch ignores not equal")
	}

	// Verify that higher-priority patterns follow the others, so that they can
	// negate them.
	merged := MergeConfigurations(local, main)
	if !slices.Equal(merged.BranchIgnores, []string{"local/*", "!local/main"}) {
		t.Error("incorrect merged branch ignores:", merged.BranchIgnores)
	}
}

// TestDefaultGitMode tests that the default Git mode of each supported session
// version is a supported, non-default value.
func TestDefaultGitMode(t *testing.T) {
	for _, version := range supportedSessionVersions {
		if mode := version.DefaultGitMode(); !mode.Supported() {
			t.Errorf("unsupported default Git mode (%s) for session version %s", mode, version)
		} else if version == Version_Version1 && mode != GitMode_GitModeDisabled {
			t.Errorf("default Git mode (%s) for session version %s is not disabled", mode, version)
		}
	}
}

// TestConfigurationRemoteSubmissionMode tests validation, comparison, and
// merging of remote submission modes, which can't be specified on an
// endpoint-specific basis, and their defaults, which follow the remote command
// mode.
func TestConfigurationRemoteSubmissionMode(t *testing.T) {
	// Verify validation.
	for _, mode := range []RemoteCommandMode{
		RemoteCommandMode_RemoteCommandModeDefault,
		RemoteCommandMode_RemoteCommandModeDisabled,
		RemoteCommandMode_RemoteCommandModeAlpha,
		RemoteCommandMode_RemoteCommandModeBeta,
		RemoteCommandMode_RemoteCommandModeBoth,
	} {
		if err := (&Configuration{RemoteSubmissionMode: mode}).EnsureValid(false); err != nil {
			t.Errorf("valid remote submission mode (%s) rejected: %v", mode, err)
		}
		if err := (&Configuration{RemoteSubmissionMode: mode}).EnsureValid(true); mode.IsDefault() && err != nil {
			t.Errorf("default remote submission mode rejected for endpoint-specific configuration: %v", err)
		} else if !mode.IsDefault() && err == nil {
			t.Errorf("remote submission mode (%s) accepted for endpoint-specific configuration", mode)
		}
	}
	if (&Configuration{RemoteSubmissionMode: RemoteCommandMode_RemoteCommandModeBoth + 1}).EnsureValid(false) == nil {
		t.Error("unsupported remote submission mode accepted")
	}

	// Verify comparison and merging.
	alpha, beta := &Configuration{RemoteSubmissionMode: RemoteCommandMode_RemoteCommandModeAlpha}, &Configuration{RemoteSubmissionMode: RemoteCommandMode_RemoteCommandModeBeta}
	if alpha.Equal(beta) || alpha.Equal(&Configuration{}) {
		t.Error("remote submission mode difference not detected")
	} else if merged := MergeConfigurations(alpha, beta); merged.RemoteSubmissionMode != beta.RemoteSubmissionMode {
		t.Error("higher-priority remote submission mode not used:", merged.RemoteSubmissionMode)
	} else if merged = MergeConfigurations(alpha, &Configuration{}); merged.RemoteSubmissionMode != alpha.RemoteSubmissionMode {
		t.Error("lower-priority remote submission mode not inherited:", merged.RemoteSubmissionMode)
	}

	// By default, each endpoint submits commands if the opposite one executes
	// them.
	for execution, expected := range map[RemoteCommandMode]RemoteCommandMode{
		RemoteCommandMode_RemoteCommandModeDisabled: RemoteCommandMode_RemoteCommandModeDisabled,
		RemoteCommandMode_RemoteCommandModeAlpha:    RemoteCommandMode_RemoteCommandModeBeta,
		RemoteCommandMode_RemoteCommandModeBeta:     RemoteCommandMode_RemoteCommandModeAlpha,
		RemoteCommandMode_RemoteCommandModeBoth:     RemoteCommandMode_RemoteCommandModeBoth,
	} {
		if actual := DefaultRemoteSubmissionMode(execution); actual != expected {
			t.Errorf("default remote submission mode for %s is %s instead of %s", execution, actual, expected)
		}
	}
}
