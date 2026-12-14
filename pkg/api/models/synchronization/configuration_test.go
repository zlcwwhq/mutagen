package synchronization

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/mutagen-io/mutagen/pkg/encoding"
	"github.com/mutagen-io/mutagen/pkg/filesystem/behavior"
	"github.com/mutagen-io/mutagen/pkg/synchronization"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core/ignore"
)

const (
	testYAMLConfiguration = `
mode: "two-way-resolved"
hash: sha256
maxEntryCount: 500
maxStagingFileSize: "1000 GB"
probeMode: "assume"
scanMode: "accelerated"
stageMode: "neighboring"

symlink:
  mode: "portable"

watch:
  mode: "force-poll"
  pollingInterval: 5

ignore:
  syntax: mutagen
  paths:
    - "ignore/this/**"
    - "!ignore/this/that"
  vcs: true

permissions:
  mode: "portable"
  defaultFileMode: 644
  defaultDirectoryMode: 0755
  defaultOwner: "george"
  defaultGroup: "presidents"

compression:
  algorithm: deflate

git: enabled

remote: true
remotePrologue: "~/.remote-prologue"
remoteSubmit: alpha
`
)

// expectedConfiguration is the configuration that's expected based on the
// human-readable configuration given above.
var expectedConfiguration = &synchronization.Configuration{
	SynchronizationMode: core.SynchronizationMode_SynchronizationModeTwoWayResolved,
	MaximumEntryCount:   500,
	// TODO: This will mis-match.
	MaximumStagingFileSize: 1000000000000,
	ProbeMode:              behavior.ProbeMode_ProbeModeAssume,
	ScanMode:               synchronization.ScanMode_ScanModeAccelerated,
	StageMode:              synchronization.StageMode_StageModeNeighboring,
	SymbolicLinkMode:       core.SymbolicLinkMode_SymbolicLinkModePortable,
	WatchMode:              synchronization.WatchMode_WatchModeForcePoll,
	WatchPollingInterval:   5,
	IgnoreSyntax:           ignore.Syntax_SyntaxMutagen,
	Ignores: []string{
		"ignore/this/**",
		"!ignore/this/that",
	},
	IgnoreVCSMode:        ignore.IgnoreVCSMode_IgnoreVCSModeIgnore,
	PermissionsMode:      core.PermissionsMode_PermissionsModePortable,
	DefaultFileMode:      0644,
	DefaultDirectoryMode: 0755,
	DefaultOwner:         "george",
	DefaultGroup:         "presidents",
	GitMode:              synchronization.GitMode_GitModeEnabled,
	RemoteCommandMode:    synchronization.RemoteCommandMode_RemoteCommandModeBoth,
	RemotePrologue:       "~/.remote-prologue",
	RemoteSubmissionMode: synchronization.RemoteCommandMode_RemoteCommandModeAlpha,
}

// TestLoadConfiguration tests loading a YAML-based session configuration.
func TestLoadConfiguration(t *testing.T) {
	// Write a valid configuration to a temporary file and defer its cleanup.
	file, err := os.CreateTemp("", "mutagen_configuration")
	if err != nil {
		t.Fatal("unable to create temporary file:", err)
	} else if _, err = file.Write([]byte(testYAMLConfiguration)); err != nil {
		t.Fatal("unable to write data to temporary file:", err)
	} else if err = file.Close(); err != nil {
		t.Fatal("unable to close temporary file:", err)
	}
	defer os.Remove(file.Name())

	// Attempt to load.
	yamlConfiguration := &Configuration{}
	if err := encoding.LoadAndUnmarshalYAML(file.Name(), yamlConfiguration); err != nil {
		t.Error("configuration loading failed:", err)
	}

	// Compute the Protocol Buffers session representation.
	configuration := yamlConfiguration.ToInternal()

	// Ensure that the resulting configuration is valid.
	if err := configuration.EnsureValid(false); err != nil {
		t.Error("derived configuration invalid:", err)
	}

	// Verify that the configuration matches what's expected.
	if configuration.SynchronizationMode != expectedConfiguration.SynchronizationMode {
		t.Error("synchronization mode mismatch:", configuration.SynchronizationMode, "!=", expectedConfiguration.SynchronizationMode)
	}
	if configuration.MaximumEntryCount != expectedConfiguration.MaximumEntryCount {
		t.Error("maximum entry count mismatch:", configuration.MaximumEntryCount, "!=", expectedConfiguration.MaximumEntryCount)
	}
	if configuration.MaximumStagingFileSize != expectedConfiguration.MaximumStagingFileSize {
		t.Error("maximum staging file size mismatch:", configuration.MaximumStagingFileSize, "!=", expectedConfiguration.MaximumStagingFileSize)
	}
	if configuration.ProbeMode != expectedConfiguration.ProbeMode {
		t.Error("probe mode mismatch:", configuration.ProbeMode, "!=", expectedConfiguration.ProbeMode)
	}
	if configuration.ScanMode != expectedConfiguration.ScanMode {
		t.Error("scan mode mismatch:", configuration.ScanMode, "!=", expectedConfiguration.ScanMode)
	}
	if configuration.StageMode != expectedConfiguration.StageMode {
		t.Error("stage mode mismatch:", configuration.StageMode, "!=", expectedConfiguration.StageMode)
	}
	if configuration.SymbolicLinkMode != expectedConfiguration.SymbolicLinkMode {
		t.Error("symbolic link mode mismatch:", configuration.SymbolicLinkMode, "!=", expectedConfiguration.SymbolicLinkMode)
	}
	if configuration.WatchMode != expectedConfiguration.WatchMode {
		t.Error("watch mode mismatch:", configuration.WatchMode, "!=", expectedConfiguration.WatchMode)
	}
	if configuration.WatchPollingInterval != expectedConfiguration.WatchPollingInterval {
		t.Error("watch polling interval mismatch:", configuration.WatchPollingInterval, "!=", expectedConfiguration.WatchPollingInterval)
	}
	if configuration.IgnoreSyntax != expectedConfiguration.IgnoreSyntax {
		t.Error("ignore syntax mismatch:", configuration.IgnoreSyntax, "!=", expectedConfiguration.IgnoreSyntax)
	}
	if len(configuration.Ignores) != len(expectedConfiguration.Ignores) {
		t.Error("ignore count mismatch:", len(configuration.Ignores), "!=", len(expectedConfiguration.Ignores))
	} else {
		for i, ignore := range configuration.Ignores {
			if ignore != expectedConfiguration.Ignores[i] {
				t.Error("ignore mismatch:", ignore, "!=", expectedConfiguration.Ignores[i], "at index", i)
			}
		}
	}
	if configuration.IgnoreVCSMode != expectedConfiguration.IgnoreVCSMode {
		t.Error("ignore VCS mode mismatch:", configuration.IgnoreVCSMode, "!=", expectedConfiguration.IgnoreVCSMode)
	}
	if configuration.PermissionsMode != expectedConfiguration.PermissionsMode {
		t.Errorf("permissions mode mismatch: %o != %o", configuration.PermissionsMode, expectedConfiguration.PermissionsMode)
	}
	if configuration.DefaultFileMode != expectedConfiguration.DefaultFileMode {
		t.Errorf("default file mode mismatch: %o != %o", configuration.DefaultFileMode, expectedConfiguration.DefaultFileMode)
	}
	if configuration.DefaultDirectoryMode != expectedConfiguration.DefaultDirectoryMode {
		t.Errorf("default directory mode mismatch: %o != %o", configuration.DefaultDirectoryMode, expectedConfiguration.DefaultDirectoryMode)
	}
	if configuration.DefaultOwner != expectedConfiguration.DefaultOwner {
		t.Error("default owner mismatch:", configuration.DefaultOwner, "!=", expectedConfiguration.DefaultOwner)
	}
	if configuration.DefaultGroup != expectedConfiguration.DefaultGroup {
		t.Error("default owner mismatch:", configuration.DefaultGroup, "!=", expectedConfiguration.DefaultGroup)
	}
	if configuration.GitMode != expectedConfiguration.GitMode {
		t.Error("Git mode mismatch:", configuration.GitMode, "!=", expectedConfiguration.GitMode)
	}
	if configuration.RemoteCommandMode != expectedConfiguration.RemoteCommandMode {
		t.Error("remote command mode mismatch:", configuration.RemoteCommandMode, "!=", expectedConfiguration.RemoteCommandMode)
	}
	if configuration.RemotePrologue != expectedConfiguration.RemotePrologue {
		t.Error("remote prologue mismatch:", configuration.RemotePrologue, "!=", expectedConfiguration.RemotePrologue)
	}
	if configuration.RemoteSubmissionMode != expectedConfiguration.RemoteSubmissionMode {
		t.Error("remote submission mode mismatch:", configuration.RemoteSubmissionMode, "!=", expectedConfiguration.RemoteSubmissionMode)
	}
}

// TestConfigurationGit tests that the top-level Git mode is converted to and
// from its internal representation and that it's encoded as expected.
func TestConfigurationGit(t *testing.T) {
	for _, mode := range []synchronization.GitMode{
		synchronization.GitMode_GitModeDefault,
		synchronization.GitMode_GitModeDisabled,
		synchronization.GitMode_GitModeEnabled,
	} {
		// Verify the conversion in both directions.
		configuration := &Configuration{Git: mode}
		if internal := configuration.ToInternal(); internal.GitMode != mode {
			t.Errorf("internal Git mode (%s) does not match original (%s)", internal.GitMode, mode)
		}
		loaded := &Configuration{}
		loaded.loadFromInternal(&synchronization.Configuration{GitMode: mode})
		if loaded.Git != mode {
			t.Errorf("loaded Git mode (%s) does not match original (%s)", loaded.Git, mode)
		}

		// Verify JSON encoding, which omits the default mode and uses text
		// representations for the others.
		encoded, err := json.Marshal(configuration)
		if err != nil {
			t.Fatalf("unable to encode configuration with Git mode (%s): %v", mode, err)
		}
		if mode.IsDefault() {
			if bytes.Contains(encoded, []byte(`"git"`)) {
				t.Errorf("default Git mode encoded: %s", encoded)
			}
		} else {
			text, _ := mode.MarshalText()
			if !bytes.Contains(encoded, []byte(`"git":"`+string(text)+`"`)) {
				t.Errorf("Git mode (%s) not encoded as expected: %s", mode, encoded)
			}
		}
	}
}

// TestConfigurationBranchIgnores tests that branch ignore patterns are converted
// to and from their internal representation and that they're encoded as
// expected.
func TestConfigurationBranchIgnores(t *testing.T) {
	patterns := []string{"local/*"}
	configuration := &Configuration{}
	configuration.loadFromInternal(&synchronization.Configuration{BranchIgnores: patterns})
	if internal := configuration.ToInternal(); !slices.Equal(internal.BranchIgnores, patterns) {
		t.Error("incorrect internal branch ignores:", internal.BranchIgnores)
	}
	if encoded, err := json.Marshal(configuration); err != nil {
		t.Fatal("unable to encode configuration:", err)
	} else if !bytes.Contains(encoded, []byte(`"ignore":{"branches":["local/*"]}`)) {
		t.Errorf("branch ignores not encoded as expected: %s", encoded)
	}
	if encoded, err := json.Marshal(&Configuration{}); err != nil {
		t.Fatal("unable to encode configuration:", err)
	} else if bytes.Contains(encoded, []byte(`"branches"`)) {
		t.Errorf("missing branch ignores encoded: %s", encoded)
	}
}

// TODO: Expand tests, including testing for invalid configurations.
