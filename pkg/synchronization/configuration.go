package synchronization

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mutagen-io/mutagen/pkg/comparison"
	"github.com/mutagen-io/mutagen/pkg/filesystem"
	"github.com/mutagen-io/mutagen/pkg/synchronization/compression"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
	"github.com/mutagen-io/mutagen/pkg/synchronization/hashing"
)

// EnsureValid ensures that Configuration's invariants are respected. The
// validation of the configuration depends on whether or not it is
// endpoint-specific.
func (c *Configuration) EnsureValid(endpointSpecific bool) error {
	// A nil configuration is not considered valid.
	if c == nil {
		return errors.New("nil configuration")
	}

	// Validate the synchronization mode.
	if endpointSpecific {
		if !c.SynchronizationMode.IsDefault() {
			return errors.New("synchronization mode cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !(c.SynchronizationMode.IsDefault() || c.SynchronizationMode.Supported()) {
			return errors.New("unknown or unsupported synchronization mode")
		}
	}

	// Verify that the hashing algorithm is unspecified or supported.
	if endpointSpecific {
		if !c.HashingAlgorithm.IsDefault() {
			return errors.New("hashing algorithm cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !c.HashingAlgorithm.IsDefault() {
			supportStatus := c.HashingAlgorithm.SupportStatus()
			if supportStatus == hashing.AlgorithmSupportStatusUnsupported {
				return errors.New("unknown or unsupported hashing algorithm")
			} else if supportStatus == hashing.AlgorithmSupportStatusRequiresLicense {
				return errors.New("hashing algorithm requires Mutagen Pro license")
			}
		}
	}

	// The maximum entry count doesn't need to be validated - any of its values
	// are technically valid regardless of the source.

	// The maximum staging file size doesn't need to be validated - any of its
	// values are technically valid regardless of the source.

	// Verify that the probe mode is unspecified or supported.
	if !(c.ProbeMode.IsDefault() || c.ProbeMode.Supported()) {
		return errors.New("unknown or unsupported probe mode")
	}

	// Verify that the scan mode is unspecified or supported.
	if !(c.ScanMode.IsDefault() || c.ScanMode.Supported()) {
		return errors.New("unknown or unsupported scan mode")
	}

	// Verify that the staging mode is unspecified or supported.
	if !(c.StageMode.IsDefault() || c.StageMode.Supported()) {
		return errors.New("unknown or unsupported staging mode")
	}

	// Verify that the symbolic link mode is unspecified or supported.
	if endpointSpecific {
		if !c.SymbolicLinkMode.IsDefault() {
			return errors.New("symbolic link mode cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !(c.SymbolicLinkMode.IsDefault() || c.SymbolicLinkMode.Supported()) {
			return errors.New("unknown or unsupported symbolic link mode")
		}
	}

	// Verify that the watch mode is unspecified or supported.
	if !(c.WatchMode.IsDefault() || c.WatchMode.Supported()) {
		return errors.New("unknown or unsupported watch mode")
	}

	// The watch polling interval doesn't need to be validated - any of its
	// values are technically valid regardless of the source.

	// Verify that the ignore syntax is unspecified or supported.
	if endpointSpecific {
		if !c.IgnoreSyntax.IsDefault() {
			return errors.New("ignore syntax cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !(c.IgnoreSyntax.IsDefault() || c.IgnoreSyntax.Supported()) {
			return errors.New("unknown or unsupported ignore syntax")
		}
	}

	// Verify that default ignores are unset for endpoint-specific
	// configurations. This field is deprecated, but existing sessions may have
	// it set, in which case we'll just prepend it to the nominal list of
	// ignores when running the session. We don't bother rejecting its presence
	// based on source. This is the only meaningful validation that we can do
	// here because we don't yet know the ignore syntax being used (even if it's
	// not a default value, it could be overridden in a different configuration
	// that will be merged on top of this one). These ignores will eventually be
	// validated (using NewIgnorer) when session creation is requested and at
	// endpoint initialization time.
	if endpointSpecific && len(c.DefaultIgnores) > 0 {
		return errors.New("default ignores cannot be specified on an endpoint-specific basis (and are deprecated)")
	}

	// Verify that ignores are unset for endpoint-specific configurations. This
	// is the only meaningful validation that we can do here because we don't
	// yet know the ignore syntax being used (even if it's not a default value,
	// it could be overridden in a different configuration that will be merged
	// on top of this one). These ignores will eventually be validated (using
	// NewIgnorer) when session creation is requested and at endpoint
	// initialization time.
	if endpointSpecific && len(c.Ignores) > 0 {
		return errors.New("ignores cannot be specified on an endpoint-specific basis")
	}

	// Verify that the VCS ignore mode is unspecified or supported.
	if endpointSpecific {
		if !c.IgnoreVCSMode.IsDefault() {
			return errors.New("VCS ignore mode cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !(c.IgnoreVCSMode.IsDefault() || c.IgnoreVCSMode.Supported()) {
			return errors.New("unknown or unsupported VCS ignore mode")
		}
	}

	// Verify that the Git mode is unspecified or supported. Like the VCS ignore
	// mode, it describes how the session as a whole interprets the
	// synchronization roots, so it can't differ between endpoints. Its
	// interaction with the VCS ignore mode can't be validated here because
	// either one may be overridden by a configuration merged on top of this
	// one, so that's checked when creating the ignorer (see NewIgnorer).
	if endpointSpecific {
		if !c.GitMode.IsDefault() {
			return errors.New("Git mode cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !(c.GitMode.IsDefault() || c.GitMode.Supported()) {
			return errors.New("unknown or unsupported Git mode")
		}
	}

	// Verify that branch ignores are valid, and unset for endpoint-specific
	// configurations. Unlike other ignores, they only have one syntax. They're
	// allowed without Git mode, in which case they have no effect, because the
	// latter may be specified by a different configuration, and so that a
	// global configuration can specify them for those sessions that use it.
	if endpointSpecific && len(c.BranchIgnores) > 0 {
		return errors.New("branch ignores cannot be specified on an endpoint-specific basis")
	} else if _, err := NewBranchIgnorer(c.BranchIgnores); err != nil {
		return err
	}

	// Verify that the permissions mode is unspecified or supported. Also
	// determine the effective permissions mode for validating file and
	// directory modes.
	var effectivePermissionsMode core.PermissionsMode
	if endpointSpecific {
		if !c.PermissionsMode.IsDefault() {
			return errors.New("permissions mode cannot be specified on an endpoint-specific basis")
		}
	} else {
		if c.PermissionsMode.IsDefault() {
			// HACK: We don't have a reference to the session version in this
			// method, so we compute the default permissions mode by using the
			// default session version for the current version of Mutagen. For
			// more information on the reasoning behind this, see the note in
			// Version.DefaultPermissionsMode.
			effectivePermissionsMode = DefaultVersion.DefaultPermissionsMode()
		} else if c.PermissionsMode.Supported() {
			effectivePermissionsMode = c.PermissionsMode
		} else {
			return errors.New("unknown or unsupported permissions mode")
		}
	}

	// Verify that the default file mode is valid for the effective permissions
	// mode.
	if c.DefaultFileMode != 0 {
		if err := core.EnsureDefaultFileModeValid(
			effectivePermissionsMode,
			filesystem.Mode(c.DefaultFileMode),
		); err != nil {
			return fmt.Errorf("invalid default file permission mode specified: %w", err)
		}
	}

	// Verify that the default directory mode is valid for the effective
	// permissions mode.
	if c.DefaultDirectoryMode != 0 {
		if err := core.EnsureDefaultDirectoryModeValid(
			effectivePermissionsMode,
			filesystem.Mode(c.DefaultDirectoryMode),
		); err != nil {
			return fmt.Errorf("invalid default directory permission mode specified: %w", err)
		}
	}

	// Verify the default owner specification.
	if c.DefaultOwner != "" {
		if kind, _ := filesystem.ParseOwnershipIdentifier(c.DefaultOwner); kind == filesystem.OwnershipIdentifierKindInvalid {
			return errors.New("invalid default owner specification")
		}
	}

	// Verify the default group specification.
	if c.DefaultGroup != "" {
		if kind, _ := filesystem.ParseOwnershipIdentifier(c.DefaultGroup); kind == filesystem.OwnershipIdentifierKindInvalid {
			return errors.New("invalid default group specification")
		}
	}

	// Verify that the compression algorithm is unspecified or supported.
	if !c.CompressionAlgorithm.IsDefault() {
		supportStatus := c.CompressionAlgorithm.SupportStatus()
		if supportStatus == compression.AlgorithmSupportStatusUnsupported {
			return errors.New("unknown or unsupported compression algorithm")
		} else if supportStatus == compression.AlgorithmSupportStatusRequiresLicense {
			return errors.New("compression algorithm requires Mutagen Pro license")
		}
	}

	// Verify that the remote command and submission modes are unspecified or
	// supported.
	if endpointSpecific {
		if !c.RemoteCommandMode.IsDefault() {
			return errors.New("remote command mode cannot be specified on an endpoint-specific basis")
		} else if !c.RemoteSubmissionMode.IsDefault() {
			return errors.New("remote submission mode cannot be specified on an endpoint-specific basis")
		}
	} else {
		if !(c.RemoteCommandMode.IsDefault() || c.RemoteCommandMode.Supported()) {
			return errors.New("unknown or unsupported remote command mode")
		} else if !(c.RemoteSubmissionMode.IsDefault() || c.RemoteSubmissionMode.Supported()) {
			return errors.New("unknown or unsupported remote submission mode")
		}
	}

	// Verify that the remote prologue path can be passed to the operating
	// system. Its existence can only be checked by the executing endpoint.
	if strings.IndexByte(c.RemotePrologue, 0) >= 0 {
		return errors.New("remote prologue path contains a null byte")
	}

	// Success.
	return nil
}

// Equal returns whether or not the configuration is equivalent to another. The
// result of this method is only valid if both configurations are valid.
func (c *Configuration) Equal(other *Configuration) bool {
	// Ensure that both are non-nil.
	if c == nil || other == nil {
		return false
	}

	// Perform an equivalence check.
	return c.SynchronizationMode == other.SynchronizationMode &&
		c.HashingAlgorithm == other.HashingAlgorithm &&
		c.MaximumEntryCount == other.MaximumEntryCount &&
		c.MaximumStagingFileSize == other.MaximumStagingFileSize &&
		c.ProbeMode == other.ProbeMode &&
		c.ScanMode == other.ScanMode &&
		c.StageMode == other.StageMode &&
		c.SymbolicLinkMode == other.SymbolicLinkMode &&
		c.WatchMode == other.WatchMode &&
		c.WatchPollingInterval == other.WatchPollingInterval &&
		c.IgnoreSyntax == other.IgnoreSyntax &&
		comparison.StringSlicesEqual(c.DefaultIgnores, other.DefaultIgnores) &&
		comparison.StringSlicesEqual(c.Ignores, other.Ignores) &&
		c.IgnoreVCSMode == other.IgnoreVCSMode &&
		c.GitMode == other.GitMode &&
		comparison.StringSlicesEqual(c.BranchIgnores, other.BranchIgnores) &&
		c.PermissionsMode == other.PermissionsMode &&
		c.DefaultFileMode == other.DefaultFileMode &&
		c.DefaultDirectoryMode == other.DefaultDirectoryMode &&
		c.DefaultOwner == other.DefaultOwner &&
		c.DefaultGroup == other.DefaultGroup &&
		c.CompressionAlgorithm == other.CompressionAlgorithm &&
		c.RemoteCommandMode == other.RemoteCommandMode &&
		c.RemotePrologue == other.RemotePrologue &&
		c.RemoteSubmissionMode == other.RemoteSubmissionMode
}

// MergeConfigurations merges two configurations of differing priorities. Both
// configurations must be non-nil.
func MergeConfigurations(lower, higher *Configuration) *Configuration {
	// Create the resulting configuration.
	result := &Configuration{}

	// Merge the synchronization mode.
	if !higher.SynchronizationMode.IsDefault() {
		result.SynchronizationMode = higher.SynchronizationMode
	} else {
		result.SynchronizationMode = lower.SynchronizationMode
	}

	// Merge the hashing algorithm.
	if !higher.HashingAlgorithm.IsDefault() {
		result.HashingAlgorithm = higher.HashingAlgorithm
	} else {
		result.HashingAlgorithm = lower.HashingAlgorithm
	}

	// Merge the maximum entry count.
	if higher.MaximumEntryCount != 0 {
		result.MaximumEntryCount = higher.MaximumEntryCount
	} else {
		result.MaximumEntryCount = lower.MaximumEntryCount
	}

	// Merge the maximum staging file size.
	if higher.MaximumStagingFileSize != 0 {
		result.MaximumStagingFileSize = higher.MaximumStagingFileSize
	} else {
		result.MaximumStagingFileSize = lower.MaximumStagingFileSize
	}

	// Merge the probing mode.
	if !higher.ProbeMode.IsDefault() {
		result.ProbeMode = higher.ProbeMode
	} else {
		result.ProbeMode = lower.ProbeMode
	}

	// Merge the scanning mode.
	if !higher.ScanMode.IsDefault() {
		result.ScanMode = higher.ScanMode
	} else {
		result.ScanMode = lower.ScanMode
	}

	// Merge the staging mode.
	if !higher.StageMode.IsDefault() {
		result.StageMode = higher.StageMode
	} else {
		result.StageMode = lower.StageMode
	}

	// Merge the symbolic link mode.
	if !higher.SymbolicLinkMode.IsDefault() {
		result.SymbolicLinkMode = higher.SymbolicLinkMode
	} else {
		result.SymbolicLinkMode = lower.SymbolicLinkMode
	}

	// Merge the watching mode.
	if !higher.WatchMode.IsDefault() {
		result.WatchMode = higher.WatchMode
	} else {
		result.WatchMode = lower.WatchMode
	}

	// Merge the polling interval.
	if higher.WatchPollingInterval != 0 {
		result.WatchPollingInterval = higher.WatchPollingInterval
	} else {
		result.WatchPollingInterval = lower.WatchPollingInterval
	}

	// Merge the ignore syntax.
	if !higher.IgnoreSyntax.IsDefault() {
		result.IgnoreSyntax = higher.IgnoreSyntax
	} else {
		result.IgnoreSyntax = lower.IgnoreSyntax
	}

	// Merge default ignores. In theory, at most one of these should be
	// non-empty, but we'll still implement it as if they both might have
	// content.
	result.DefaultIgnores = append(result.DefaultIgnores, lower.DefaultIgnores...)
	result.DefaultIgnores = append(result.DefaultIgnores, higher.DefaultIgnores...)

	// Merge ignores.
	result.Ignores = append(result.Ignores, lower.Ignores...)
	result.Ignores = append(result.Ignores, higher.Ignores...)

	// Merge the VCS ignore mode.
	if !higher.IgnoreVCSMode.IsDefault() {
		result.IgnoreVCSMode = higher.IgnoreVCSMode
	} else {
		result.IgnoreVCSMode = lower.IgnoreVCSMode
	}

	// Merge the Git mode.
	if !higher.GitMode.IsDefault() {
		result.GitMode = higher.GitMode
	} else {
		result.GitMode = lower.GitMode
	}

	// Merge branch ignores.
	result.BranchIgnores = append(result.BranchIgnores, lower.BranchIgnores...)
	result.BranchIgnores = append(result.BranchIgnores, higher.BranchIgnores...)

	// Merge the permissions mode.
	if !higher.PermissionsMode.IsDefault() {
		result.PermissionsMode = higher.PermissionsMode
	} else {
		result.PermissionsMode = lower.PermissionsMode
	}

	// Merge the default file mode.
	if higher.DefaultFileMode != 0 {
		result.DefaultFileMode = higher.DefaultFileMode
	} else {
		result.DefaultFileMode = lower.DefaultFileMode
	}

	// Merge the default directory mode.
	if higher.DefaultDirectoryMode != 0 {
		result.DefaultDirectoryMode = higher.DefaultDirectoryMode
	} else {
		result.DefaultDirectoryMode = lower.DefaultDirectoryMode
	}

	// Merge the default owner.
	if higher.DefaultOwner != "" {
		result.DefaultOwner = higher.DefaultOwner
	} else {
		result.DefaultOwner = lower.DefaultOwner
	}

	// Merge the default group.
	if higher.DefaultGroup != "" {
		result.DefaultGroup = higher.DefaultGroup
	} else {
		result.DefaultGroup = lower.DefaultGroup
	}

	// Merge the compression algorithm.
	if !higher.CompressionAlgorithm.IsDefault() {
		result.CompressionAlgorithm = higher.CompressionAlgorithm
	} else {
		result.CompressionAlgorithm = lower.CompressionAlgorithm
	}

	// Merge the remote command mode.
	if !higher.RemoteCommandMode.IsDefault() {
		result.RemoteCommandMode = higher.RemoteCommandMode
	} else {
		result.RemoteCommandMode = lower.RemoteCommandMode
	}

	// Merge the remote prologue.
	if higher.RemotePrologue != "" {
		result.RemotePrologue = higher.RemotePrologue
	} else {
		result.RemotePrologue = lower.RemotePrologue
	}

	// Merge the remote submission mode.
	if !higher.RemoteSubmissionMode.IsDefault() {
		result.RemoteSubmissionMode = higher.RemoteSubmissionMode
	} else {
		result.RemoteSubmissionMode = lower.RemoteSubmissionMode
	}

	// Done.
	return result
}
