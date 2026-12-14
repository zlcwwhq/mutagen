package remote

import (
	"errors"
	"fmt"
	"slices"

	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
)

const (
	// controlStreamBufferSize is the buffer size to use for control stream
	// buffering. It should be ideally large enough to fill the kernel buffer
	// for whatever stream is being used as a transport, which in our case is
	// typically an OS pipe.
	controlStreamCompressedBufferSize = 64 * 1024
	// controlStreamCompressorBufferSize is the buffer size to use for
	// compressor input and decompressor output.
	controlStreamUncompressedBufferSize = 64 * 1024
	// maximumRepositoryChunkSize is the maximum size of the data in a
	// RepositoryChunk, which bounds the size of the messages that transmit
	// packs.
	maximumRepositoryChunkSize = 256 * 1024
)

// ensureValid ensures that the InitializeSynchronizationRequest's invariants
// are respected.
func (r *InitializeSynchronizationRequest) ensureValid() error {
	// A nil initialize request is not valid.
	if r == nil {
		return errors.New("nil initialize request")
	}

	// Ensure that the session identifier is non-empty.
	if r.Session == "" {
		return errors.New("empty session identifier")
	}

	// Ensure that the session version is supported.
	if !r.Version.Supported() {
		return errors.New("unsupported session version")
	}

	// Ensure that the configuration is valid.
	if err := r.Configuration.EnsureValid(false); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	// Ensure that the root path is non-empty.
	if r.Root == "" {
		return errors.New("empty root path")
	}

	// There's no need to validate Alpha - either value is correct.

	// Success.
	return nil
}

// ensureValid ensures that the InitializeSynchronizationResponse's invariants
// are respected.
func (r *InitializeSynchronizationResponse) ensureValid() error {
	// A nil initialize response is not valid.
	if r == nil {
		return errors.New("nil initialize response")
	}

	// Success.
	return nil
}

// ensureValid ensures that the PollRequest's invariants are respected.
func (r *PollRequest) ensureValid() error {
	// A nil poll request is not valid.
	if r == nil {
		return errors.New("nil poll request")
	}

	// Success.
	return nil
}

// ensureValid ensures that the PollCompletionRequest's invariants are
// respected.
func (r *PollCompletionRequest) ensureValid() error {
	// A nil poll completion request is not valid.
	if r == nil {
		return errors.New("nil poll completion request")
	}

	// Success.
	return nil
}

// ensureValid ensures that the PollResponse's invariants are respected.
func (r *PollResponse) ensureValid() error {
	// A nil poll response is not valid.
	if r == nil {
		return errors.New("nil poll response")
	}

	// Success.
	return nil
}

// ensureValid ensures that the ScanRequest's invariants are respected.
func (r *ScanRequest) ensureValid() error {
	// A nil scan request is not valid.
	if r == nil {
		return errors.New("nil scan request")
	}

	// Ensure that the baseline snapshot signature is valid.
	if err := r.BaselineSnapshotSignature.EnsureValid(); err != nil {
		return fmt.Errorf("invalid baseline snapshot signature: %w", err)
	}

	// Full is correct regardless of value, so no validation is required.

	// Ensure that the submodules are GitLink entries at paths other than the
	// root.
	for path, link := range r.Submodules {
		if path == "" {
			return errors.New("submodule at root")
		} else if link == nil || link.Kind != core.EntryKind_GitLink {
			return errors.New("submodule entry isn't a Git entry")
		} else if err := link.EnsureValid(true); err != nil {
			return fmt.Errorf("invalid submodule entry: %w", err)
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that the ScanCompletionRequest's invariants are
// respected.
func (r *ScanCompletionRequest) ensureValid() error {
	// A nil scan completion request is not valid.
	if r == nil {
		return errors.New("nil scan completion request")
	}

	// Success.
	return nil
}

// ensureValid ensures that the ScanResponse's invariants are respected.
func (r *ScanResponse) ensureValid() error {
	// A nil scan response is not valid.
	if r == nil {
		return errors.New("nil scan response")
	}

	// Ensure that each snapshot delta operation is valid.
	for _, operation := range r.SnapshotDelta {
		if err := operation.EnsureValid(); err != nil {
			return fmt.Errorf("invalid snapshot delta operation: %w", err)
		}
	}

	// If an error is set, then make sure that no snapshot delta was provided.
	if r.Error != "" {
		if len(r.SnapshotDelta) > 0 {
			return errors.New("non-empty snapshot delta present on error")
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that the StageRequest's invariants are respected.
func (r *StageRequest) ensureValid() error {
	// A nil stage request is not valid.
	if r == nil {
		return errors.New("nil stage request")
	}

	// Ensure that there are a non-zero number of paths. This isn't an invariant
	// that we really *need* to enforce, as our logic is capable of handling it,
	// but it's a useful check to make sure that the client is avoiding
	// transmission in these cases.
	if len(r.Paths) == 0 {
		return errors.New("no paths present")
	}

	// NOTE: We could perform an additional check that the specified paths are
	// unique, but this isn't quite so cheap, and it won't break anything if
	// they're not.

	// HACK: We don't verify that the paths are valid (and we'd have a hard time
	// doing so in any sense other than syntactically) because we use the
	// filesystem.Opener infrastructure to properly traverse the synchronization
	// root. It would also be expensive to verify the correctness of these paths
	// and it would be of little benefit. I'd class this as a hack because it's
	// sort of a layering violation (the message shouldn't know about the code
	// that uses it), but I'm willing to live with it because the message is so
	// tightly coupled to the endpoint implementation anyway.

	// Ensure that the number of digests matches the number of paths.
	if len(r.Digests) != len(r.Paths) {
		return errors.New("digest count does not match path count")
	}

	// NOTE: We could perform an additional check that the specified digests are
	// valid, but this isn't really necessary, and we'd have to handle varying
	// digest lengths.

	// Success.
	return nil
}

// ensureValid ensures that StageResponse's invariants are respected.
func (r *StageResponse) ensureValid(paths []string) error {
	// A nil stage response is not valid.
	if r == nil {
		return errors.New("nil stage response")
	}

	// Verify that path and signature counts are sane. We have to take into
	// account the shorthand that's used when all paths are requested.
	p, s := len(r.Paths), len(r.Signatures)
	if p == 0 && s > 0 {
		if s != len(paths) {
			return errors.New("signature count does not match original path count")
		}
		p = s
	}
	if p != s {
		return errors.New("number of paths not equal to number of signatures")
	} else if p > len(paths) {
		return errors.New("number of paths requested greater than original path count")
	}

	// Verify that all signatures are valid.
	for _, signature := range r.Signatures {
		if err := signature.EnsureValid(); err != nil {
			return fmt.Errorf("invalid rsync signature: %w", err)
		}
	}

	// Verify that paths and signatures are not present if there's an error.
	if r.Error != "" {
		if len(r.Paths) > 0 {
			return errors.New("paths/signatures present on error")
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that SupplyRequest's invariants are respected.
func (r *SupplyRequest) ensureValid() error {
	// A nil supply request is not valid.
	if r == nil {
		return errors.New("nil supply request")
	}

	// Ensure that the number of paths matches the number of signatures.
	if len(r.Paths) != len(r.Signatures) {
		return errors.New("number of paths does not match number of signatures")
	}

	// Ensure that all signatures are valid.
	for _, s := range r.Signatures {
		if err := s.EnsureValid(); err != nil {
			return fmt.Errorf("invalid base signature detected: %w", err)
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that TransitionRequest's invariants are respected.
func (r *TransitionRequest) ensureValid() error {
	// A nil transition request is not valid.
	if r == nil {
		return errors.New("nil transition request")
	}

	// Ensure that each change is valid. Each should contain only synchronizable
	// content.
	for _, change := range r.Transitions {
		if err := change.EnsureValid(true); err != nil {
			return fmt.Errorf("invalid transition: %w", err)
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that the TransitionCompletionRequest's invariants are
// respected.
func (r *TransitionCompletionRequest) ensureValid() error {
	// A nil transition completion request is not valid.
	if r == nil {
		return errors.New("nil transition completion request")
	}

	// Success.
	return nil
}

// ensureValid ensures that TransitionResponse's invariants are respected.
func (r *TransitionResponse) ensureValid(expectedCount int) error {
	// A nil transition response is not valid.
	if r == nil {
		return errors.New("nil transition response")
	}

	// Ensure that the number of results matches the number expected.
	if len(r.Results) != expectedCount {
		return errors.New("unexpected number of results returned")
	}

	// Validate that each result is a valid archive. Each should contain only
	// synchronizable content.
	for _, result := range r.Results {
		if err := result.EnsureValid(true); err != nil {
			return fmt.Errorf("invalid result returned: %w", err)
		}
	}

	// Validate that each problem is a valid problem specification.
	for _, problem := range r.Problems {
		if err := problem.EnsureValid(); err != nil {
			return fmt.Errorf("invalid problem returned: %w", err)
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that EndpointRequest's invariants are respected.
func (r *EndpointRequest) ensureValid() error {
	// A nil endpoint request is not valid.
	if r == nil {
		return errors.New("nil endpoint request")
	}

	// Ensure that exactly one field is set.
	set := 0
	if r.Poll != nil {
		set++
	}
	if r.Scan != nil {
		set++
	}
	if r.Stage != nil {
		set++
	}
	if r.Supply != nil {
		set++
	}
	if r.Transition != nil {
		set++
	}
	if r.StageRepository != nil {
		set++
	}
	if r.SupplyRepository != nil {
		set++
	}
	if r.TransitionRepository != nil {
		set++
	}
	if r.StageCommits != nil {
		set++
	}
	if r.TransitionBranches != nil {
		set++
	}
	if set != 1 {
		return errors.New("invalid number of fields set")
	}

	// Success.
	return nil
}

// validCommit determines whether or not a commit identifier has the length of
// a SHA-1 or a SHA-256 commit identifier.
func validCommit(commit []byte) bool {
	return len(commit) == 20 || len(commit) == 32
}

// validCommits determines whether or not all commit identifiers in a list have
// a valid length (see validCommit).
func validCommits(commits [][]byte) bool {
	return !slices.ContainsFunc(commits, func(commit []byte) bool { return !validCommit(commit) })
}

// ensureValid ensures that StageRepositoryRequest's invariants are respected.
func (r *StageRepositoryRequest) ensureValid() error {
	// A nil repository staging request is not valid.
	if r == nil {
		return errors.New("nil repository staging request")
	}

	// Ensure that the action is valid.
	if err := r.Action.EnsureValid(); err != nil {
		return fmt.Errorf("invalid repository action: %w", err)
	}

	// Success.
	return nil
}

// ensureValid ensures that StageRepositoryResponse's invariants are respected.
func (r *StageRepositoryResponse) ensureValid() error {
	// A nil repository staging response is not valid.
	if r == nil {
		return errors.New("nil repository staging response")
	}

	// Ensure that the commits are valid.
	if !validCommits(r.Haves) {
		return errors.New("invalid commit")
	}

	// Ensure that nothing else is present if there's an error.
	if r.Error != "" && (len(r.Haves) > 0 || r.Receive) {
		return errors.New("commits or pack request present on error")
	}

	// Success.
	return nil
}

// ensureValid ensures that SupplyRepositoryRequest's invariants are respected.
func (r *SupplyRepositoryRequest) ensureValid() error {
	// A nil repository supply request is not valid.
	if r == nil {
		return errors.New("nil repository supply request")
	}

	// Ensure that there are commits and that all of them are valid.
	if len(r.Commits) == 0 {
		return errors.New("no commits requested")
	} else if !validCommits(r.Commits) || !validCommits(r.Haves) {
		return errors.New("invalid commit")
	}

	// Success.
	return nil
}

// ensureValid ensures that RepositoryChunk's invariants are respected.
func (c *RepositoryChunk) ensureValid() error {
	// A nil repository chunk is not valid.
	if c == nil {
		return errors.New("nil repository chunk")
	}

	// Ensure that the chunk either carries data or ends the pack, and that
	// only the end of the pack carries a problem.
	if len(c.Data) > maximumRepositoryChunkSize {
		return errors.New("repository chunk too large")
	} else if c.Done && len(c.Data) > 0 {
		return errors.New("data present at end of pack")
	} else if !c.Done && c.Problem != "" {
		return errors.New("problem present before end of pack")
	}

	// Success.
	return nil
}

// ensureValid ensures that SupplyRepositoryResponse's invariants are respected.
func (r *SupplyRepositoryResponse) ensureValid() error {
	// A nil repository supply response is not valid.
	if r == nil {
		return errors.New("nil repository supply response")
	}

	// Ensure that the problem, if any, is valid.
	if r.Problem != nil {
		if err := r.Problem.EnsureValid(); err != nil {
			return fmt.Errorf("invalid problem: %w", err)
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that TransitionRepositoryRequest's invariants are
// respected.
func (r *TransitionRepositoryRequest) ensureValid() error {
	// A nil repository transition request is not valid.
	if r == nil {
		return errors.New("nil repository transition request")
	}

	// Ensure that the action is valid.
	if err := r.Action.EnsureValid(); err != nil {
		return fmt.Errorf("invalid repository action: %w", err)
	}

	// Success.
	return nil
}

// ensureValid ensures that TransitionRepositoryResponse's invariants are
// respected.
func (r *TransitionRepositoryResponse) ensureValid() error {
	// A nil repository transition response is not valid.
	if r == nil {
		return errors.New("nil repository transition response")
	}

	// Ensure that there's either a valid result or an error.
	if r.Error != "" {
		if r.Result != nil {
			return errors.New("result present on error")
		}
	} else if err := r.Result.EnsureValid(); err != nil {
		return fmt.Errorf("invalid repository result: %w", err)
	}

	// Success.
	return nil
}

// ensureValid ensures that StageCommitsRequest's invariants are respected.
func (r *StageCommitsRequest) ensureValid() error {
	// A nil commit staging request is not valid.
	if r == nil {
		return errors.New("nil commit staging request")
	}

	// Ensure that the commits are valid.
	if !validCommits(r.Commits) {
		return errors.New("invalid commit")
	}

	// Success.
	return nil
}

// ensureValid ensures that StageCommitsResponse's invariants are respected.
func (r *StageCommitsResponse) ensureValid() error {
	// A nil commit staging response is not valid.
	if r == nil {
		return errors.New("nil commit staging response")
	}

	// Ensure that the commits are valid.
	if !validCommits(r.Missing) || !validCommits(r.Haves) {
		return errors.New("invalid commit")
	}

	// Ensure that a pack is only expected if there are missing commits.
	if r.Receive && len(r.Missing) == 0 {
		return errors.New("pack request without missing commits")
	}

	// Ensure that nothing else is present if there's an error.
	if r.Error != "" && (len(r.Missing) > 0 || len(r.Haves) > 0 || r.Receive) {
		return errors.New("commits or pack request present on error")
	}

	// Success.
	return nil
}

// ensureValid ensures that TransitionBranchesRequest's invariants are
// respected.
func (r *TransitionBranchesRequest) ensureValid() error {
	// A nil branch transition request is not valid.
	if r == nil {
		return errors.New("nil branch transition request")
	}

	// Ensure that the actions are valid.
	for _, action := range r.Actions {
		if err := action.EnsureValid(); err != nil {
			return fmt.Errorf("invalid branch action: %w", err)
		}
	}

	// Success.
	return nil
}

// ensureValid ensures that TransitionBranchesResponse's invariants are
// respected, given the number of actions that were requested.
func (r *TransitionBranchesResponse) ensureValid(expected int) error {
	// A nil branch transition response is not valid.
	if r == nil {
		return errors.New("nil branch transition response")
	}

	// Ensure that there's either an error or a valid result for each action.
	if r.Error != "" {
		if len(r.Results) > 0 {
			return errors.New("results present on error")
		}
		return nil
	} else if len(r.Results) != expected {
		return errors.New("incorrect number of results")
	}
	for _, result := range r.Results {
		if err := result.EnsureValid(); err != nil {
			return fmt.Errorf("invalid branch result: %w", err)
		}
	}

	// Success.
	return nil
}
