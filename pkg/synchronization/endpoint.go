package synchronization

import (
	"context"

	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
	"github.com/mutagen-io/mutagen/pkg/synchronization/rsync"
)

// RepositoryReceiver receives a pack of Git objects for the repository at an
// endpoint's synchronization root (see Endpoint.StageRepository and
// Endpoint.StageCommits).
type RepositoryReceiver interface {
	// Receive receives the next part of the pack.
	Receive(data []byte) error
	// Finish ends the pack. A non-empty problem means that the supplier
	// couldn't produce the pack, in which case the receiver discards what it
	// has received. Failures to store the pack aren't errors: they leave the
	// endpoint without the objects, which TransitionRepository and
	// TransitionBranches report.
	Finish(problem string) error
}

// Endpoint defines the interface to which synchronization endpoints must
// adhere for a single session. It provides all primitives necessary to support
// synchronization. None of its methods should be considered safe for concurrent
// invocation except Shutdown. If any method returns an error, the endpoint
// should be considered failed and no more of its methods (other than Shutdown)
// should be invoked.
type Endpoint interface {
	// Poll performs a one-shot polling operation for filesystem modifications
	// in the endpoint's root. It blocks until either an event occurs, the
	// provided context is cancelled, or an error occurs. In the first two cases
	// it returns nil and in the latter case it returns the error that occurred.
	Poll(ctx context.Context) error

	// Scan performs a scan of the endpoint's synchronization root. If a non-nil
	// ancestor is passed, then it will be used as a baseline for a deltified
	// snapshot transfer if the endpoint is remote. The ancestor may be nil, in
	// which case the transfer of the initial snapshot may be less than optimal.
	// The submodules are the ancestor's GitLink entries, keyed by the paths of
	// the submodules that contain them (see core.Entry.Submodules), which tell
	// an endpoint in Git mode two things. The seeds that they carry identify
	// its records of having populated submodules that the ancestor has
	// absorbed, so that it can discard them, while it reports the rest in the
	// snapshot (see core.Snapshot.Seeds). Their commits identify the
	// submodules that have another commit checked out, whose working trees it
	// describes in the snapshot (see core.Snapshot.SubmoduleStatuses). They're
	// passed separately because a remote endpoint doesn't receive the
	// ancestor. The full parameter forces the function to perform a full (but
	// still warm) scan, avoiding any acceleration that might be available on
	// the endpoint.
	// The function returns the scan result, any error that occurred while
	// trying to perform the scan, and a boolean indicating whether or not to
	// re-try the scan if an error occurred. Any non-fatal problems encountered
	// during the scan can be extracted from the resulting content, and any
	// other problems with the endpoint's content are in the snapshot's
	// warnings.
	Scan(ctx context.Context, ancestor *core.Entry, submodules map[string]*core.Entry, full bool) (*core.Snapshot, error, bool)

	// Stage performs file staging on the endpoint. It accepts a list of file
	// paths and a separate list of desired digests corresponding to those
	// paths. If these lists do not have the same length, then this method must
	// return an error. For optimal performance, the paths should be passed in
	// depth-first traversal order. This method will filter the list of required
	// paths based on what is already available from previously interrupted
	// staging operations and what can be staged directly from the endpoint
	// filesystem (e.g. in cases of renames and copies), and then return a list
	// of paths, their respective signatures, and a receiver to receive them.
	// The returned path list must maintain the relative order of elements from
	// the original list and must be a subset of that list. If the filtered list
	// of paths is empty (and the error non-nil), then all paths were either
	// already staged or able to be staged from the endpoint filesystem, and the
	// receiver must be nil. Otherwise, the receiver must be non-nil and must be
	// finalized (i.e. transmitted to) before subsequent methods can be invoked
	// on the endpoint. This method is allowed to modify the provided argument
	// slices. If the returned receiver fails, the endpoint should be considered
	// tainted and not used (though shutdown can and should still be invoked).
	Stage(paths []string, digests [][]byte) ([]string, []*rsync.Signature, rsync.Receiver, error)

	// Supply transmits files in a streaming fashion using the rsync algorithm
	// to the specified receiver.
	Supply(paths []string, signatures []*rsync.Signature, receiver rsync.Receiver) error

	// Transition performs the specified transitions on the endpoint. It returns
	// the respective results of the specified change operations, a list of
	// non-fatal problems encountered during the transition operation, a boolean
	// indicating whether or not the endpoint was missing staged files, and any
	// error occurred while trying to perform the transition operation.
	// TODO: Should we consider pre-emptability for transition? It could
	// probably be done by just checking for cancellation during each transition
	// path and reporting "cancelled" for problems arising after that, but
	// usually the long-blocking transitions are going to be the ones where
	// we're creating the root with a huge number of files and wouldn't catch
	// cancellation until they're all done anyway.
	Transition(ctx context.Context, transitions []*core.Change) ([]*core.Entry, []*core.Problem, bool, error)

	// StageRepository prepares the endpoint, in Git mode, to apply an action
	// to the repository at its synchronization root (see TransitionRepository)
	// by receiving the Git objects that the action's target commit needs. It
	// returns the commits that the endpoint has (such as its current commit),
	// whose history a supplier can leave out, and a receiver for a pack of the
	// rest. If the endpoint already has the objects, or if it can't apply the
	// action anyway (such as because its root doesn't exist yet), then the
	// receiver is nil, and TransitionRepository reports any problem. If the
	// receiver is non-nil, then it must be finished (see SupplyRepository)
	// before other methods are invoked. If the receiver fails, the endpoint
	// should be considered tainted, like after a failed rsync receiver.
	StageRepository(ctx context.Context, action *core.RepositoryAction) ([][]byte, RepositoryReceiver, error)

	// StageCommits prepares the endpoint, in Git mode, to apply actions to the
	// branches of the repository at its synchronization root (see
	// TransitionBranches) by receiving the Git objects that the specified
	// commits need. It returns those of the commits that the endpoint is
	// missing, the commits that it has, whose history a supplier can leave
	// out, and a receiver for a pack of the missing commits. The receiver is
	// nil if there are none, or if it couldn't be created, in which case
	// TransitionBranches reports the problem, and it's otherwise subject to the
	// same rules as StageRepository's.
	StageCommits(ctx context.Context, commits [][]byte) ([][]byte, [][]byte, RepositoryReceiver, error)

	// SupplyRepository writes a pack with the objects that commits need in the
	// repository at the endpoint's synchronization root, apart from those
	// that the specified commits (which the receiving endpoint has) provide, to
	// a receiver, and then finishes the receiver. Commits that the endpoint
	// doesn't have are ignored. If the endpoint can't produce the pack (such as
	// because its repository is shallow), then it finishes the receiver with a
	// problem, which it also returns, rather than failing.
	SupplyRepository(ctx context.Context, commits, haves [][]byte, receiver RepositoryReceiver) (*core.Problem, error)

	// TransitionRepository applies an action to the repository at the
	// endpoint's synchronization root in Git mode, using the objects that
	// StageRepository received. Failures to apply the action are reported in
	// the result rather than as errors.
	TransitionRepository(ctx context.Context, action *core.RepositoryAction) (*core.RepositoryResult, error)

	// TransitionBranches applies actions to branches of the repository at the
	// endpoint's synchronization root in Git mode, using the objects that
	// StageCommits received. It returns the results of the actions, in the same
	// order, which report failures to apply them.
	TransitionBranches(ctx context.Context, actions []*core.RepositoryBranchAction) ([]*core.RepositoryResult, error)

	// Shutdown terminates any resources associated with the endpoint. For local
	// endpoints, Shutdown will not preempt calls, but for remote endpoints it
	// will because it closes the underlying connection to the endpoint
	// (actually, it terminates that connection). Shutdown can safely be called
	// concurrently with other methods, though it's only recommended when you
	// don't want the possibility of preempting the method (e.g. in Transition)
	// or you know that the operation can continue and terminate on its own
	// (e.g. in Scan). Shutdown should only be invoked once.
	Shutdown() error
}
