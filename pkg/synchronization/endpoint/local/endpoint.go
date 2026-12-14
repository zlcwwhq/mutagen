package local

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/mutagen-io/mutagen/pkg/encoding"
	"github.com/mutagen-io/mutagen/pkg/filesystem"
	"github.com/mutagen-io/mutagen/pkg/filesystem/behavior"
	"github.com/mutagen-io/mutagen/pkg/filesystem/watching"
	"github.com/mutagen-io/mutagen/pkg/logging"
	"github.com/mutagen-io/mutagen/pkg/remote"
	"github.com/mutagen-io/mutagen/pkg/sidecar"
	"github.com/mutagen-io/mutagen/pkg/state"
	"github.com/mutagen-io/mutagen/pkg/synchronization"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core/fastpath"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core/ignore"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core/ignore/gitignore"
	"github.com/mutagen-io/mutagen/pkg/synchronization/endpoint/local/staging"
	"github.com/mutagen-io/mutagen/pkg/synchronization/rsync"
	"github.com/mutagen-io/mutagen/pkg/timeutil"
)

const (
	// pollSignalCoalescingWindow is the time interval over which triggering of
	// the polling channel will be coalesced.
	pollSignalCoalescingWindow = 20 * time.Millisecond
	// minimumCacheSaveInterval is the minimum interval at which caches are
	// written to disk asynchronously.
	minimumCacheSaveInterval = 60 * time.Second
	// watchPollScanSignalCoalescingWindow is the time interval over which
	// triggering of scan operations by the non-recursive watch in watchPoll
	// will be coalesced.
	watchPollScanSignalCoalescingWindow = 10 * time.Millisecond
)

// reifiedWatchMode describes a fully reified watch mode based on the watch mode
// specified for the endpoint and the availability of modes on the system.
type reifiedWatchMode uint8

const (
	// reifiedWatchModeDisabled indicates that watching has been disabled.
	reifiedWatchModeDisabled reifiedWatchMode = iota
	// reifiedWatchModePoll indicates poll-based watching is in use.
	reifiedWatchModePoll
	// reifiedWatchModeRecursive indicates that recursive watching is in use.
	reifiedWatchModeRecursive
)

// endpoint provides a local, in-memory implementation of
// synchronization.Endpoint for local files.
type endpoint struct {
	// logger is the underlying logger. This field is static and thus safe for
	// concurrent usage.
	logger *logging.Logger
	// root is the synchronization root. This field is static and thus safe for
	// concurrent reads.
	root string
	// readOnly determines whether or not the endpoint should be operating in a
	// read-only mode (i.e. it is the source of unidirectional synchronization).
	// This field is static and thus safe for concurrent reads.
	readOnly bool
	// maximumEntryCount is the maximum number of entries that the endpoint will
	// synchronize. This field is static and thus safe for concurrent reads.
	maximumEntryCount uint64
	// watchMode indicates the watch mode being used. This field is static and
	// thus safe for concurrent reads.
	watchMode reifiedWatchMode
	// accelerationAllowed indicates whether or not scan acceleration is
	// allowed. This field is static and thus safe for concurrent reads.
	accelerationAllowed bool
	// probeMode is the probe mode. This field is static and thus safe for
	// concurrent reads.
	probeMode behavior.ProbeMode
	// symbolicLinkMode is the symbolic link mode. This field is static and thus
	// safe for concurrent reads.
	symbolicLinkMode core.SymbolicLinkMode
	// permissionsMode is the permissions mode. This field is static and thus
	// safe for concurrent reads.
	permissionsMode core.PermissionsMode
	// defaultFileMode is the default file permission mode to use in "portable"
	// permission propagation. This field is static and thus safe for concurrent
	// reads.
	defaultFileMode filesystem.Mode
	// defaultDirectoryMode is the default directory permission mode to use in
	// "portable" permission propagation. This field is static and thus safe for
	// concurrent reads.
	defaultDirectoryMode filesystem.Mode
	// defaultOwnership is the default ownership specification to use in
	// "portable" permission propagation. This field is static and thus safe for
	// concurrent reads.
	defaultOwnership *filesystem.OwnershipSpecification
	// gitMode indicates whether or not the session is in Git mode. This field
	// is static and thus safe for concurrent reads.
	gitMode bool
	// branchIgnorer determines whether or not the session ignores a branch in
	// Git mode (see synchronization.NewBranchIgnorer). This field is static and
	// thus safe for concurrent use.
	branchIgnorer func(string) bool
	// gitProvider is the provider used to operate on submodules, which is only
	// set in Git mode. This field is static and the provider is safe for
	// concurrent usage.
	gitProvider *gitProvider
	// scope is the registration of the content that the endpoint synchronizes
	// (see remote.RegisterScope), or nil if it couldn't be registered. This
	// field is static and thus safe for concurrent reads.
	scope io.Closer
	// workerCancel cancels any background worker Goroutines for the endpoint.
	// This field is static and thus safe for concurrent invocation.
	workerCancel context.CancelFunc
	// saveCacheSignal is used to signal to the cache saving Goroutine that a
	// cache save operation should occur. It is buffered with a capacity of 1
	// and should be written to in a non-blocking fashion. It is never closed.
	// This field is static and thus safe for concurrent usage.
	saveCacheSignal chan<- struct{}
	// saveCacheDone is closed when the cache saving Goroutine has completed. It
	// will never have values written to it and will only be closed, so a
	// receive that returns indicates closure. This field is static and thus
	// safe for concurrent receive operations.
	saveCacheDone <-chan struct{}
	// watchDone is closed when the watching Goroutine has completed. It will
	// never have values written to it and will only be closed, so a receive
	// that returns indicates closure. This field is static and thus safe for
	// concurrent receive operations.
	watchDone <-chan struct{}
	// gitFetcherDone is closed when the Goroutine that fetches commits for
	// submodules in the background (see gitFetcher) has exited. It's only set
	// in Git mode. This field is static and thus safe for concurrent receive
	// operations.
	gitFetcherDone <-chan struct{}
	// pollSignal is the coalescer used to signal Poll callers. This field is
	// static and thus safe for concurrent usage.
	pollSignal *state.Coalescer
	// recursiveWatchRetryEstablish is a channel used by Transition to signal to
	// the recursive watching Goroutine (if any) that it should try to
	// re-establish watching. It is a non-buffered channel, with reads only
	// occurring when the recursive watching Goroutine is waiting to retry watch
	// establishment and writes only occurring in a non-blocking fashion
	// (meaning this is a best-effort signaling mechanism (with a fallback to a
	// timer-based signal)). This field is static and never closed, and is thus
	// safe for concurrent send operations.
	recursiveWatchRetryEstablish chan struct{}
	// scanLock serializes access to accelerate, recheckPaths, snapshot, hasher,
	// cache, ignorer, ignoreCache, cacheWriteError, and lastScanEntryCount.
	// This lock is not required by the Endpoint interface (which doesn't permit
	// concurrent usage), but rather the endpoint's background worker Goroutines
	// for cache saving and filesystem watching. This lock notably excludes
	// coverage of scannedSinceLastStageCall, scannedSinceLastTransitionCall,
	// lastReturnedScanCache, lastReturnedScanSnapshotDecomposesUnicode, and
	// lastReturnedScanEntryCount, which are only updated by Scan and read by
	// Stage and Transition, thus making them safe under Endpoint's
	// (non-concurrent) interface.
	//
	// Instead of being implemented as a mutex, this lock is implemented as a
	// semaphore, allowing for preemption when waiting on its acquisition. This
	// can be useful (for example) in Scan calls that might be blocked waiting
	// for an initial accelerated watching scan to complete.
	//
	// Concretely, this lock is implemented as a channel with a single element
	// that must be held for the holder to be considered in control of the lock.
	// The lockScanLock and unlockScanLock methods should be used to manage
	// control of the lock.
	scanLock chan struct{}
	// accelerate indicates that the Scan function should attempt to accelerate
	// scanning by using data from a background watcher Goroutine.
	accelerate bool
	// recheckPaths is the set of re-check paths to use when accelerating scans
	// in recursive watching mode. This map will be non-nil if and only if
	// accelerate is true and recursive watching is being used.
	recheckPaths map[string]bool
	// snapshot is the snapshot from the last scan.
	snapshot *core.Snapshot
	// hasher is the hasher used for scans.
	hasher hash.Hash
	// cache is the cache from the last successful scan on the endpoint.
	cache *core.Cache
	// ignorer is the ignorer to use for scans.
	ignorer ignore.Ignorer
	// ignoreCache is the ignore cache from the last successful scan on the
	// endpoint. It remains nil in Git mode (see scan).
	ignoreCache ignore.IgnoreCache
	// gitRepositories records what repositories contributed to the rules that
	// produced the decisions in snapshot, in Git mode (see scan). It's nil
	// until a scan succeeds, and it's always nil outside of Git mode.
	gitRepositories *gitignore.Repositories
	// cacheWriteError is the last error encountered when trying to write the
	// cache to disk, if any.
	cacheWriteError error
	// lastScanEntryCount is the entry count at the time of the last scan.
	lastScanEntryCount uint64
	// scannedSinceLastStageCall tracks whether or not a scan operation has
	// occurred since the last staging operation.
	scannedSinceLastStageCall bool
	// scannedSinceLastTransitionCall tracks whether or not a scan operation has
	// occurred since the last transitioning operation.
	scannedSinceLastTransitionCall bool
	// lastReturnedScanCache is the cache corresponding to the last snapshot
	// returned by Scan. This may be different than cache and is tracked
	// separately because Transition (in order to function correctly) requires
	// the cache corresponding to the snapshot that resulted in its operations.
	lastReturnedScanCache *core.Cache
	// lastReturnedScanSnapshotDecomposesUnicode is the value of
	// DecomposesUnicode from the last snapshot returned by Scan. Despite very
	// likely being the same as the value in the current snapshot, it needs to
	// be tracked separately for the same reasons as lastReturnedScanCache.
	lastReturnedScanSnapshotDecomposesUnicode bool
	// lastReturnedScanEntryCount is the entry count of the last snapshot
	// returned by Scan. It's tracked separately from lastScanEntryCount (which
	// background scans may update between Scan and Transition) because
	// Transition needs the entry count of the snapshot that resulted in its
	// operations to validate and account for the entries that they remove.
	lastReturnedScanEntryCount uint64
	// stager is the staging coordinator. It is not safe for concurrent usage,
	// but since Endpoint doesn't allow concurrent usage, we know that the
	// stager will only be used in at most one of Stage or Transition methods at
	// any given time.
	stager stager
	// transitionHasher is the hasher used by transitions to verify the
	// contents of files whose cached digests are racy. It's separate from
	// hasher, which background scans use without coordinating with Transition.
	transitionHasher hash.Hash
	// repositoryReceiver is the receiver returned by the last call to
	// StageRepository or StageCommits, if it hasn't been finished yet. Like
	// stager, it's only used by the methods of Endpoint (and by Shutdown).
	repositoryReceiver *repositoryReceiver
	// repositoryProblem explains why the objects that the last call to
	// StageRepository or StageCommits requested didn't arrive, if they didn't,
	// for use by TransitionRepository or TransitionBranches.
	repositoryProblem string
}

// NewEndpoint creates a new local endpoint instance using the specified session
// metadata and options.
func NewEndpoint(
	logger *logging.Logger,
	root string,
	sessionIdentifier string,
	version synchronization.Version,
	configuration *synchronization.Configuration,
	alpha bool,
) (synchronization.Endpoint, error) {
	// Determine if the endpoint is running in a read-only mode.
	synchronizationMode := configuration.SynchronizationMode
	if synchronizationMode.IsDefault() {
		synchronizationMode = version.DefaultSynchronizationMode()
	}
	unidirectional := synchronizationMode == core.SynchronizationMode_SynchronizationModeOneWaySafe ||
		synchronizationMode == core.SynchronizationMode_SynchronizationModeOneWayReplica
	readOnly := alpha && unidirectional

	// Compute the effective hashing algorithm and create the hasher factory.
	hashingAlgorithm := configuration.HashingAlgorithm
	if hashingAlgorithm.IsDefault() {
		hashingAlgorithm = version.DefaultHashingAlgorithm()
	}
	hasherFactory := hashingAlgorithm.Factory()

	// Determine the maximum entry count.
	maximumEntryCount := configuration.MaximumEntryCount
	if maximumEntryCount == 0 {
		maximumEntryCount = version.DefaultMaximumEntryCount()
	}

	// Determine the maximum staging file size.
	maximumStagingFileSize := configuration.MaximumStagingFileSize
	if maximumStagingFileSize == 0 {
		maximumStagingFileSize = version.DefaultMaximumStagingFileSize()
	}

	// Compute the effective watch mode.
	watchMode := configuration.WatchMode
	if watchMode.IsDefault() {
		watchMode = version.DefaultWatchMode()
	}

	// Compute the actual (reified) watch mode.
	var actualWatchMode reifiedWatchMode
	var nonRecursiveWatchingAllowed bool
	if watchMode == synchronization.WatchMode_WatchModePortable {
		if watching.RecursiveWatchingSupported {
			actualWatchMode = reifiedWatchModeRecursive
		} else {
			actualWatchMode = reifiedWatchModePoll
			nonRecursiveWatchingAllowed = true
		}
	} else if watchMode == synchronization.WatchMode_WatchModeForcePoll {
		actualWatchMode = reifiedWatchModePoll
	} else if watchMode == synchronization.WatchMode_WatchModeNoWatch {
		actualWatchMode = reifiedWatchModeDisabled
	} else {
		panic("unhandled watch mode")
	}

	// Compute the effective scan mode and determine whether or not scan
	// acceleration is allowed.
	scanMode := configuration.ScanMode
	if scanMode.IsDefault() {
		scanMode = version.DefaultScanMode()
	}
	accelerationAllowed := scanMode == synchronization.ScanMode_ScanModeAccelerated

	// Compute the effective probe mode.
	probeMode := configuration.ProbeMode
	if probeMode.IsDefault() {
		probeMode = version.DefaultProbeMode()
	}

	// Compute the effective symbolic link mode.
	symbolicLinkMode := configuration.SymbolicLinkMode
	if symbolicLinkMode.IsDefault() {
		symbolicLinkMode = version.DefaultSymbolicLinkMode()
	}

	// Create the ignorer.
	ignorer, err := synchronization.NewIgnorer(configuration, version)
	if err != nil {
		return nil, err
	}

	// Determine whether or not the session is in Git mode, and create the
	// function that determines which branches it ignores.
	gitMode := synchronization.GitModeEnabled(configuration, version)
	branchIgnorer, err := synchronization.NewBranchIgnorer(configuration.BranchIgnores)
	if err != nil {
		return nil, err
	}

	// Track whether or not any non-default ownership or directory permissions
	// are set. We don't care about non-default file permissions since we're
	// only tracking this to set volume root ownership and permissions in
	// sidecar containers.
	var nonDefaultOwnershipOrDirectoryPermissionsSet bool

	// Compute the effective permissions mode.
	permissionsMode := configuration.PermissionsMode
	if permissionsMode.IsDefault() {
		permissionsMode = version.DefaultPermissionsMode()
	}

	// Compute the effective default file mode.
	defaultFileMode := filesystem.Mode(configuration.DefaultFileMode)
	if defaultFileMode == 0 {
		defaultFileMode = version.DefaultFileMode()
	}

	// Compute the effective default directory mode.
	defaultDirectoryMode := filesystem.Mode(configuration.DefaultDirectoryMode)
	if defaultDirectoryMode == 0 {
		defaultDirectoryMode = version.DefaultDirectoryMode()
	} else {
		nonDefaultOwnershipOrDirectoryPermissionsSet = true
	}

	// Compute the effective owner specification.
	defaultOwnerSpecification := configuration.DefaultOwner
	if defaultOwnerSpecification == "" {
		defaultOwnerSpecification = version.DefaultOwnerSpecification()
	} else {
		nonDefaultOwnershipOrDirectoryPermissionsSet = true
	}

	// Compute the effective owner group specification.
	defaultGroupSpecification := configuration.DefaultGroup
	if defaultGroupSpecification == "" {
		defaultGroupSpecification = version.DefaultGroupSpecification()
	} else {
		nonDefaultOwnershipOrDirectoryPermissionsSet = true
	}

	// Compute the effective ownership specification.
	defaultOwnership, err := filesystem.NewOwnershipSpecification(
		defaultOwnerSpecification,
		defaultGroupSpecification,
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create ownership specification: %w", err)
	}

	// Compute the cache path if this isn't an ephemeral endpoint.
	cachePath, err := pathForCache(sessionIdentifier, alpha)
	if err != nil {
		return nil, fmt.Errorf("unable to compute/create cache path: %w", err)
	}

	// Load any existing cache. If it fails to load or validate, just replace it
	// with an empty one.
	// TODO: Should we let validation errors bubble up? They may be indicative
	// of something bad.
	cache := &core.Cache{}
	if encoding.LoadAndUnmarshalProtobuf(cachePath, cache) != nil {
		cache = &core.Cache{}
	} else if cache.EnsureValid() != nil {
		cache = &core.Cache{}
	}

	// Check if this endpoint is running inside a sidecar container and, if so,
	// whether or not the root exists beneath a volume mount point (which it
	// almost certainly does, but that's not guaranteed). We track the latter
	// condition by whether or not sidecarVolumeMountPoint is non-empty.
	var sidecarVolumeMountPoint string
	if sidecar.EnvironmentIsSidecar() {
		sidecarVolumeMountPoint = sidecar.VolumeMountPointForPath(root)
	}

	// Compute the effective staging mode. If no mode has been explicitly set
	// and the synchronization root is a volume mount point in a Mutagen sidecar
	// container, then use internal staging for better performance. Otherwise,
	// use either the explicitly specified staging mode or the default staging
	// mode.
	stageMode := configuration.StageMode
	var useSidecarVolumeMountPointAsInternalStagingRoot bool
	if stageMode.IsDefault() {
		if sidecarVolumeMountPoint != "" {
			stageMode = synchronization.StageMode_StageModeInternal
			useSidecarVolumeMountPointAsInternalStagingRoot = true
		} else {
			stageMode = version.DefaultStageMode()
		}
	}

	// Compute the staging root path and whether or not it should be hidden.
	var stagingRoot string
	var hideStagingRoot bool
	if stageMode == synchronization.StageMode_StageModeMutagen {
		stagingRoot, err = pathForMutagenStagingRoot(sessionIdentifier, alpha)
	} else if stageMode == synchronization.StageMode_StageModeNeighboring {
		stagingRoot, err = pathForNeighboringStagingRoot(root, sessionIdentifier, alpha)
		hideStagingRoot = true
	} else if stageMode == synchronization.StageMode_StageModeInternal {
		if useSidecarVolumeMountPointAsInternalStagingRoot {
			stagingRoot, err = pathForInternalStagingRoot(sidecarVolumeMountPoint, sessionIdentifier, alpha)
		} else {
			stagingRoot, err = pathForInternalStagingRoot(root, sessionIdentifier, alpha)
		}
		hideStagingRoot = true
	} else {
		panic("unhandled staging mode")
	}
	if err != nil {
		return nil, fmt.Errorf("unable to compute staging root: %w", err)
	}

	// HACK: If non-default ownership or permissions have been set and the
	// synchronization root is a volume mount point in a Mutagen sidecar
	// container with no pre-existing content, then set the ownership and
	// permissions of the synchronization root to match those of the session.
	// This is a heuristic to work around the fact that Docker volumes don't
	// allow ownership specification at creation time, either via the command
	// line or Compose.
	// TODO: Should this be restricted to Linux containers?
	if nonDefaultOwnershipOrDirectoryPermissionsSet && root == sidecarVolumeMountPoint {
		if err := sidecar.SetVolumeOwnershipAndPermissionsIfEmpty(
			filepath.Base(sidecarVolumeMountPoint),
			defaultOwnership,
			defaultDirectoryMode,
		); err != nil {
			return nil, fmt.Errorf("unable to set ownership and permissions for sidecar volume: %w", err)
		}
	}

	// Register the content that the endpoint synchronizes, whether or not the
	// session runs remote commands, so that remote --pull, run on this system,
	// doesn't write content that the endpoint synchronizes. Registration only
	// supports that check, so failure to register doesn't prevent
	// synchronization. Nothing beyond this point fails, so the registration is
	// always removed by Shutdown.
	scope, err := remote.RegisterScope(sessionIdentifier, alpha, root, synchronization.EffectiveIgnores(configuration, version))
	if err != nil {
		logger.Warn("Unable to register synchronized content for remote --pull:", err)
	}

	// Create a cancellable context in which the endpoint's background worker
	// Goroutines will operate.
	workerCtx, workerCancel := context.WithCancel(context.Background())

	// Create channels to signal and track the cache saving Goroutine.
	saveCacheSignal := make(chan struct{}, 1)
	saveCacheDone := make(chan struct{})

	// Create a channel to track the watch Goroutine.
	watchDone := make(chan struct{})

	// Create the scan lock.
	scanLock := make(chan struct{}, 1)
	scanLock <- struct{}{}

	// Create the endpoint.
	endpoint := &endpoint{
		logger:                       logger,
		root:                         root,
		readOnly:                     readOnly,
		maximumEntryCount:            maximumEntryCount,
		watchMode:                    actualWatchMode,
		accelerationAllowed:          accelerationAllowed,
		probeMode:                    probeMode,
		symbolicLinkMode:             symbolicLinkMode,
		permissionsMode:              permissionsMode,
		defaultFileMode:              defaultFileMode,
		defaultDirectoryMode:         defaultDirectoryMode,
		defaultOwnership:             defaultOwnership,
		gitMode:                      gitMode,
		scope:                        scope,
		workerCancel:                 workerCancel,
		saveCacheSignal:              saveCacheSignal,
		saveCacheDone:                saveCacheDone,
		watchDone:                    watchDone,
		pollSignal:                   state.NewCoalescer(pollSignalCoalescingWindow),
		recursiveWatchRetryEstablish: make(chan struct{}),
		scanLock:                     scanLock,
		hasher:                       hasherFactory(),
		cache:                        cache,
		ignorer:                      ignorer,
		branchIgnorer:                branchIgnorer,
		stager: staging.NewStager(
			stagingRoot,
			hideStagingRoot,
			maximumStagingFileSize,
			hasherFactory,
		),
		transitionHasher: hasherFactory(),
	}

	// In Git mode, create the provider used to operate on submodules and start
	// the Goroutine that fetches commits for them in the background, which
	// wakes the session when it's fetched something.
	if gitMode {
		endpoint.gitProvider = newGitProvider(
			logger.Sublogger("git"),
			root,
			sessionIdentifier,
			ignorer,
			hasherFactory,
			probeMode,
			symbolicLinkMode,
			permissionsMode,
			endpoint.pollSignal.Strobe,
		)
		gitFetcherDone := make(chan struct{})
		endpoint.gitFetcherDone = gitFetcherDone
		go func() {
			endpoint.gitProvider.fetcher.run(workerCtx)
			close(gitFetcherDone)
		}()
	}

	// Start the cache saving Goroutine.
	go func() {
		endpoint.saveCache(workerCtx, cachePath, saveCacheSignal)
		close(saveCacheDone)
	}()

	// Compute the effective watch polling interval.
	watchPollingInterval := configuration.WatchPollingInterval
	if watchPollingInterval == 0 {
		watchPollingInterval = version.DefaultWatchPollingInterval()
	}

	// Start the watching Goroutine.
	go func() {
		if actualWatchMode == reifiedWatchModePoll {
			endpoint.watchPoll(workerCtx, watchPollingInterval, nonRecursiveWatchingAllowed)
		} else if actualWatchMode == reifiedWatchModeRecursive {
			endpoint.watchRecursive(workerCtx, watchPollingInterval)
		}
		close(watchDone)
	}()

	// Success.
	return endpoint, nil
}

// lockScanLock acquires the scan lock in a preemptable fashion. To disable
// preemption, pass context.Background(). This method returns true if the lock
// is acquired and false otherwise. It will only return false if preemption
// occurred via the provided context.
func (e *endpoint) lockScanLock(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-e.scanLock:
		return true
	}
}

// unlockScanLock releases the scan lock. It should only be called by the
// current holder of the scan lock.
func (e *endpoint) unlockScanLock() {
	e.scanLock <- struct{}{}
}

// saveCache serializes the cache and writes the result to disk at regular
// intervals. It runs as a background Goroutine for all endpoints.
func (e *endpoint) saveCache(ctx context.Context, cachePath string, signal <-chan struct{}) {
	// Track the last saved cache. If it hasn't changed, there's no point in
	// rewriting it. It's safe to keep a reference to the cache since caches are
	// treated as immutable. The only cost is (possibly) keeping an old cache
	// around until the next write cycle, but that's a relatively small price to
	// pay to avoid unnecessary disk writes, and in the common case of
	// accelerated scanning with no re-check paths, a new cache won't be
	// generated anyway, so we won't be carrying anything extra around.
	var lastSavedCache *core.Cache

	// Track the last cache save time.
	var lastSaveTime time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-signal:
			// If it's been less than our minimum cache save interval, then skip
			// this save request.
			now := time.Now()
			if now.Sub(lastSaveTime) < minimumCacheSaveInterval {
				continue
			}

			// Grab the scan lock.
			e.lockScanLock(context.Background())

			// If the cache hasn't changed since the last write, then skip this
			// save request.
			if e.cache == lastSavedCache {
				e.unlockScanLock()
				continue
			}

			// Save the cache.
			e.logger.Debug("Saving cache to disk")
			if err := encoding.MarshalAndSaveProtobuf(cachePath, e.cache); err != nil {
				e.logger.Error("Cache save failed:", err)
				e.cacheWriteError = err
				e.unlockScanLock()
				return
			}

			// Update our state.
			lastSavedCache = e.cache
			lastSaveTime = now

			// Release the cache lock.
			e.unlockScanLock()
		}
	}
}

// watchPoll is the watch loop for poll-based watching, with optional support
// for using native non-recursive watching facilities to reduce notification
// latency on frequently updated contents.
func (e *endpoint) watchPoll(ctx context.Context, pollingInterval uint32, nonRecursiveWatchingAllowed bool) {
	// Create a sublogger.
	logger := e.logger.Sublogger("polling")

	// Create a ticker to regulate polling and defer its shutdown.
	ticker := time.NewTicker(time.Duration(pollingInterval) * time.Second)
	defer ticker.Stop()

	// Track whether or not it's our first iteration in the polling loop. We
	// adjust some behaviors in that case.
	first := true

	// Track the previous snapshot.
	previous := &core.Snapshot{}

	// In Git mode, track what HEAD identified in the repository at the root at
	// the time of the previous scan (see rootHeadFingerprint).
	var previousHead string

	// If non-recursive watching is available, then set up a non-recursive
	// watcher (and ensure its termination). Since non-recursive watching is a
	// best-effort basis to reduce latency, we don't try to re-establish this
	// watcher if it fails.
	var watcher watching.NonRecursiveWatcher
	var watchEvents <-chan string
	var watchErrors <-chan error
	if nonRecursiveWatchingAllowed && watching.NonRecursiveWatchingSupported {
		logger.Debug("Creating non-recursive watcher")
		if w, err := watching.NewNonRecursiveWatcher(); err != nil {
			logger.Debug("Unable to create non-recursive watcher:", err)
		} else {
			logger.Debug("Successfully created non-recursive watcher")
			watcher = w
			watchEvents = watcher.Events()
			watchErrors = watcher.Errors()
			defer func() {
				if watcher != nil {
					watcher.Terminate()
				}
			}()
		}
	}

	// Create (and defer termination of) a coalescer that we can use to drive
	// polling when using non-recursive watching. This is only required if a
	// non-recursive watcher is established, but tracking an event channel and
	// strobe method conditionally would make this code even uglier.
	performScanSignal := state.NewCoalescer(watchPollScanSignalCoalescingWindow)
	defer performScanSignal.Terminate()

	// Loop until cancellation, performing polling at the specified interval.
	for {
		// Set behaviors based on whether or not this is our first time in the
		// loop. If this is our first time in the loop, then we skip waiting,
		// because our ticker won't fire its first event until after the polling
		// duration has elapsed, and we'd like a baseline scan before that. The
		// reason we want a baseline scan before that is that we'll ignore
		// modifications on our first successful scan. The reason for ignoring
		// these modifications is that we'll be comparing against zero-valued
		// variables and are thus certain to see modifications if there is
		// existing content on disk. Since the controller already skips polling
		// (if watching is enabled) on its first synchronization cycle, there's
		// no point for us to also send a notification, because if both
		// endpoints did this, you'd see up to three scans on session startup.
		// Of course, if our scan fails on the first try, then we'll allow a
		// notification (due to these "artificial" modifications) to be sent
		// after the first successful scan, but that will at least occur after
		// the initial polling duration.
		var skipWaiting, ignoreModifications bool
		if first {
			skipWaiting = true
			ignoreModifications = true
			first = false
		}

		// Unless we're skipping waiting, wait for cancellation, a tick event,
		// a notification from our non-recursive watches, or a coalesced event.
		if !skipWaiting {
			select {
			case <-ctx.Done():
				// Log termination.
				logger.Debug("Polling terminated")

				// Ensure that accelerated watching is disabled, if necessary.
				if e.accelerationAllowed {
					e.lockScanLock(context.Background())
					e.accelerate = false
					e.unlockScanLock()
				}

				// Terminate polling.
				return
			case <-ticker.C:
				logger.Debug("Received timer-based polling signal")
			case <-performScanSignal.Signals():
				logger.Debug("Received event-driven polling signal")
			case err := <-watchErrors:
				// Log the error.
				logger.Debug("Non-recursive watching error:", err)

				// Terminate the watcher and nil it out. We don't bother trying
				// to re-establish it. Also nil out the errors channel in case
				// the watcher pumps any additional errors into it (in which
				// case we don't want to trigger this code again on a nil
				// watcher). We'll allow event channels to continue since they
				// may contain residual events.
				watcher.Terminate()
				watcher = nil
				watchErrors = nil

				// Strobe the re-scan signal an continue polling.
				performScanSignal.Strobe()
				continue
			case path := <-watchEvents:
				// Filter temporary files and log the event. Non-recursive
				// watchers return absolute paths, and thus we can't use our
				// fast-path base name calculation for leaf name calculations.
				// Fortunately, we don't need to perform the same total path
				// prefix check as recursive watching since we know that
				// temporary directories will never be added to the watcher
				// (since they'll never be included in the scan), and thus we'll
				// never see changes to their contents that would need to be
				// filtered out. For the same reason, we don't need the filter
				// that recursive watching uses in Git mode: .git entries are
				// never included in the scan either, and even if an event for
				// one were to arrive here, it would only result in a scan,
				// which wakes the session only if it finds that content has
				// changed.
				ignore := strings.HasPrefix(filepath.Base(path), filesystem.TemporaryNamePrefix)
				if ignore {
					logger.Tracef("Ignoring event path: \"%s\"", path)
					continue
				} else {
					logger.Tracef("Processing event path: \"%s\"", path)
				}

				// Strobe the re-scan signal and continue polling.
				performScanSignal.Strobe()
				continue
			}
		}

		// Grab the scan lock.
		e.lockScanLock(context.Background())

		// Disable the use of the existing scan results.
		e.accelerate = false

		// Perform a scan. If there's an error, then assume it's due to
		// concurrent modification. In that case, release the scan lock and
		// strobe the poll events channel. The controller can then perform a
		// full scan.
		logger.Debug("Performing filesystem scan")
		if err := e.scan(ctx, nil, nil); err != nil {
			// Log the error.
			logger.Debug("Scan failed:", err)

			// Release the scan lock.
			e.unlockScanLock()

			// Strobe the poll signal and continue polling.
			e.pollSignal.Strobe()
			continue
		}

		// If our scan was successful, then we know that the scan results
		// will be okay to return for the next Scan call, though we only
		// indicate that acceleration should be used if the endpoint allows it.
		e.accelerate = e.accelerationAllowed
		if e.accelerate {
			logger.Debug("Accelerated scanning now available")
		}

		// Extract scan parameters so that we can release the scan lock.
		snapshot := e.snapshot

		// Release the scan lock.
		e.unlockScanLock()

		// Check for modifications.
		modified := !snapshot.Equal(previous)

		// In Git mode, a commit or a change of branch in the repository at the
		// root doesn't change anything that scans see, since the root's Git
		// directory isn't scanned, but the session still has to propagate it,
		// so we check whether what HEAD and the branches identify has changed as
		// well. This is subject to the same treatment of the first iteration as
		// the scan.
		if e.gitMode {
			head := e.rootHeadFingerprint(ctx)
			if head != previousHead {
				logger.Debug("HEAD or a branch changed in the repository at the root")
				modified = true
			}
			previousHead = head
		}

		// If we have a working non-recursive watcher, or we're performing trace
		// logging, then perform a full diff to determine what's changed. This
		// will let us determine the most recently updated paths that we should
		// watch, as well as establish those watches. Any watch establishment
		// errors will be reported on the watch errors channel.
		if watcher != nil || logger.Level() >= logging.LevelTrace {
			changes := core.Diff(previous.Content, snapshot.Content)
			for _, change := range changes {
				logger.Tracef("Observed change at \"%s\"", change.Path)
				if watcher != nil && change.New != nil &&
					(change.New.Kind == core.EntryKind_Directory ||
						change.New.Kind == core.EntryKind_File) {
					watcher.Watch(filepath.Join(e.root, change.Path))
				}
			}
		}

		// Update our tracking parameters.
		previous = snapshot

		// If we've seen modifications, and we're not ignoring them, then strobe
		// the poll events channel.
		if modified && !ignoreModifications {
			// Log the modifications.
			logger.Debug("Modifications detected")

			// Strobe the poll signal.
			e.pollSignal.Strobe()
		} else {
			// Log the lack of modifications.
			logger.Debug("No unignored modifications detected")
		}
	}
}

// watchRecursive is the watch loop for platforms where native recursive
// watching facilities are available.
func (e *endpoint) watchRecursive(ctx context.Context, pollingInterval uint32) {
	// Create a sublogger.
	logger := e.logger.Sublogger("watching")

	// Convert the polling interval to a duration.
	pollingDuration := time.Duration(pollingInterval) * time.Second

	// Track our recursive watcher and ensure that it's stopped when we return.
	var watcher watching.RecursiveWatcher
	defer func() {
		if watcher != nil {
			watcher.Terminate()
		}
	}()

	// Create a timer, initially stopped and drained, that we can use to
	// regulate waiting periods. Also, ensure that it's stopped when we return.
	timer := time.NewTimer(0)
	timeutil.StopAndDrainTimer(timer)
	defer timer.Stop()

	// Loop until cancellation.
	var err error
WatchEstablishment:
	for {
		// Attempt to establish the watch.
		logger.Debug("Attempting to establish recursive watch")
		watcher, err = watching.NewRecursiveWatcher(e.root)
		if err != nil {
			// Log the failure.
			logger.Debug("Unable to establish recursive watch:", err)

			// Strobe the poll signal (since nothing else will be driving
			// synchronization from this endpoint at this point in time).
			e.pollSignal.Strobe()

			// Wait to retry watch establishment.
			timer.Reset(pollingDuration)
			select {
			case <-ctx.Done():
				logger.Debug("Watching terminated while waiting for establishment")
				return
			case <-timer.C:
				continue
			case <-e.recursiveWatchRetryEstablish:
				logger.Debug("Received recursive watch establishment suggestion")
				timeutil.StopAndDrainTimer(timer)
				continue
			}
		}
		logger.Debug("Watch successfully established")

		// If accelerated scanning is allowed, then reset the timer (which won't
		// be running) to fire immediately in the event loop in order to try
		// enabling acceleration. The handler for the timer will take care of
		// strobing the poll signal once the scan is done (that way there's not
		// immediate contention for the scan lock). If accelerated scanning
		// isn't allowed, then just strobe the poll signal here since
		// establishment of the watch is worth signaling (and necessary on the
		// first pass through the loop).
		if e.accelerationAllowed {
			timer.Reset(0)
		} else {
			e.pollSignal.Strobe()
		}

		// Loop and process events.
		for {
			select {
			case <-ctx.Done():
				// Log termination.
				logger.Debug("Watching terminated")

				// Ensure that accelerated watching is disabled, if necessary.
				if e.accelerationAllowed {
					e.lockScanLock(context.Background())
					e.accelerate = false
					e.recheckPaths = nil
					e.unlockScanLock()
				}

				// Terminate watching.
				return
			case <-timer.C:
				// Log the acceleration attempt.
				logger.Debug("Attempting to enable accelerated scanning")

				// Attempt to perform a baseline scan to enable acceleration.
				e.lockScanLock(context.Background())
				if err := e.scan(ctx, nil, nil); err != nil {
					logger.Debug("Unable to perform baseline scan:", err)
					timer.Reset(pollingDuration)
				} else {
					logger.Debug("Accelerated scanning now available")
					e.accelerate = true
					e.recheckPaths = make(map[string]bool)
				}
				e.unlockScanLock()

				// Strobe the poll signal, regardless of outcome. The likely
				// outcome is that we succeeded in enabling acceleration, but
				// even if not, we'll still want to drive a synchronization
				// cycle if this is the first pass through the loop.
				e.pollSignal.Strobe()
			case err := <-watcher.Errors():
				// Log the error.
				logger.Debug("Recursive watching error:", err)

				// If acceleration is allowed on the endpoint, then disable scan
				// acceleration and clear out the re-check paths.
				if e.accelerationAllowed {
					e.lockScanLock(context.Background())
					e.accelerate = false
					e.recheckPaths = nil
					e.unlockScanLock()
				}

				// Stop and drain the timer, which may be running.
				timeutil.StopAndDrainTimer(timer)

				// Strobe the poll signal since something has occurred that's
				// killed our watch.
				e.pollSignal.Strobe()

				// Terminate the watcher.
				watcher.Terminate()
				watcher = nil

				// If the watcher failed due to an internal event overflow, then
				// events are likely happening on disk faster than we can
				// process them. In that case, wait one polling interval before
				// attempting to re-establish the watch.
				if err == watching.ErrWatchInternalOverflow {
					logger.Debug("Waiting before watch re-establishment")
					timer.Reset(pollingDuration)
					select {
					case <-ctx.Done():
						return
					case <-timer.C:
					}
				}

				// Retry watch establishment.
				continue WatchEstablishment
			case path := <-watcher.Events():
				// Filter temporary files and log the event. Recursive watchers
				// return watch-root-relative paths, so we can use our fast-path
				// base name calculation for leaf name calculations. We also
				// check the entire path for a temporary prefix to identify
				// temporary directories (whose contents may have non-temporary
				// names, such as in the case of internal staging directories).
				// In Git mode, we also have to filter Git's own activity. Scans
				// don't include it, so it couldn't change anything, and a
				// command that fails but updates files in a Git directory would
				// otherwise wake the session in a loop. An event for a Git
				// entry itself is relevant if it changed what the directory
				// containing it contributes to the rules, such as when a Git
				// directory is moved into a directory, which can be all that
				// the watcher reports. Its path then makes an accelerated scan
				// re-check the directory, which notices the change (see scan).
				ignore := strings.HasPrefix(path, filesystem.TemporaryNamePrefix) ||
					strings.HasPrefix(fastpath.Base(path), filesystem.TemporaryNamePrefix)
				if !ignore && e.gitMode {
					if directory, ok := gitEntryEventDirectory(path); ok {
						ignore = !e.gitEntryChanged(directory)
					} else {
						ignore = !gitModeEventRelevant(path)
					}
				}
				if ignore {
					logger.Tracef("Ignoring event path: \"%s\"", path)
					continue
				} else {
					logger.Tracef("Processing event path: \"%s\"", path)
				}

				// If acceleration is allowed (and currently available) on the
				// endpoint, then register the path as a re-check path. We only
				// need to do this if acceleration is already available,
				// otherwise we're still in a pre-baseline scan state and don't
				// need to record these events.
				if e.accelerationAllowed {
					e.lockScanLock(context.Background())
					if e.accelerate {
						e.recheckPaths[path] = true
					}
					e.unlockScanLock()
				}

				// Strobe the poll signal to signal the event.
				e.pollSignal.Strobe()
			}
		}
	}
}

// Poll implements the Poll method for local endpoints.
func (e *endpoint) Poll(ctx context.Context) error {
	// Wait for either cancellation or an event.
	select {
	case <-ctx.Done():
	case <-e.pollSignal.Signals():
	}

	// Done.
	return nil
}

// scan is the internal function which performs a scan operation on the root and
// updates the endpoint scan parameters. The caller must hold the scan lock.
func (e *endpoint) scan(ctx context.Context, baseline *core.Snapshot, recheckPaths map[string]bool) error {
	// Determine the ignorer and ignore cache to use. In Git mode, ignore
	// decisions depend on the contents of rule files, which are read from disk
	// during the scan, and whose contents can change without any change to the
	// session's configuration. Thus, each scan uses a new ignorer that reads
	// them again, and decisions can't be carried over from a previous scan by
	// the ignore cache, because that would hide rule changes from scans that
	// aren't accelerated (i.e. in poll-based watching and when flushing). For
	// this reason, we also don't retain the ignore cache that the scan
	// generates.
	ignorer, ignoreCache := e.ignorer, e.ignoreCache
	var gitIgnorer ignore.DirectoryIgnorer
	if e.gitMode {
		gitIgnorer = gitignore.NewIgnorer(e.root, e.ignorer)
		ignorer, ignoreCache = gitIgnorer, nil
	}

	// Perform a full (warm) scan, watching for errors.
	var snapshot *core.Snapshot
	var newCache *core.Cache
	var newIgnoreCache ignore.IgnoreCache
	var err error
	if e.gitMode {
		snapshot, newCache, newIgnoreCache, err = core.ScanGitMode(
			ctx,
			e.root,
			baseline, recheckPaths,
			e.hasher, e.cache,
			ignorer, ignoreCache,
			e.probeMode,
			e.symbolicLinkMode,
			e.permissionsMode,
			e.gitProvider,
		)
	} else {
		snapshot, newCache, newIgnoreCache, err = core.Scan(
			ctx,
			e.root,
			baseline, recheckPaths,
			e.hasher, e.cache,
			ignorer, ignoreCache,
			e.probeMode,
			e.symbolicLinkMode,
			e.permissionsMode,
		)
	}
	if err != nil {
		return err
	}

	// In Git mode, a scan with a baseline reuses the decisions of the scans
	// before it beneath the directories that it doesn't re-check, which were
	// made for what repositories contributed to the rules then. If the scan's
	// ignorer found something else for a directory that it re-checked, then
	// whatever the scan reused beneath that directory may be stale, so we
	// perform a full scan instead. This is how a directory that has become the
	// top level of a nested repository is noticed, whose subdirectories the
	// scan would otherwise reuse with the decisions of an ordinary directory,
	// and how a change during the scan to one that the scans before it found is
	// noticed right away.
	if e.gitMode && baseline != nil {
		reused := func(directory string) bool {
			return isDirectoryInSnapshot(baseline.Content, directory)
		}
		if !e.gitRepositories.Agrees(gitIgnorer, reused) {
			e.logger.Debug("Repositories changed since the baseline, performing full scan")
			return e.scan(ctx, nil, nil)
		}
	}

	// Update the snapshot.
	e.snapshot = snapshot

	// Update caches.
	e.cache = newCache
	if !e.gitMode {
		e.ignoreCache = newIgnoreCache
	}

	// In Git mode, record what repositories contributed to the rules. A scan
	// with a baseline only reads the rules for the paths that it re-checks,
	// and it reuses the decisions of the scans before it for everything else,
	// so what it records only extends what they recorded (which remains nil if
	// they didn't succeed).
	if e.gitMode {
		if repositories := gitignore.RecordedRepositories(gitIgnorer); baseline == nil {
			e.gitRepositories = repositories
		} else {
			e.gitRepositories.Include(repositories)
		}
	}

	// Update the last scan entry count.
	e.lastScanEntryCount = snapshot.Content.Count()

	// Trigger an asynchronous cache save operation.
	select {
	case e.saveCacheSignal <- struct{}{}:
	default:
	}

	// Success.
	return nil
}

// Scan implements the Scan method for local endpoints.
func (e *endpoint) Scan(ctx context.Context, _ *core.Entry, submodules map[string]*core.Entry, full bool) (*core.Snapshot, error, bool) {
	// Compute the snapshot.
	snapshot, err, tryAgain := e.lockAndScan(ctx, full)
	if err != nil {
		return nil, err, tryAgain
	}

	// In Git mode, process the records of submodule populations, describe the
	// working trees of submodules that have moved to another commit, attach
	// warnings about the content of the snapshot, and examine the repository
	// at the root. Doing this here means that it happens once per
	// synchronization cycle and not for the watching Goroutines' scans. We've
	// released the scan lock by this point so that running Git doesn't get in
	// the way of the watching Goroutines. Since the snapshot may be the
	// baseline of the next scan, and it's compared with previous snapshots by
	// poll-based watching, it stays free of seeds, statuses, warnings, and the
	// repository, and we only return a copy of it that has them.
	// The statuses have to be determined after the scan, so that a file that
	// Git says is the commit's either was the commit's when it was scanned or
	// has changed since, in which case transitions refuse to replace it.
	if e.gitMode {
		var seeds []string
		for _, link := range submodules {
			if link.GetSeed() != "" {
				seeds = append(seeds, link.Seed)
			}
		}
		populations, warnings, err := e.gitProvider.populations(snapshot.Content, seeds)
		if err != nil {
			return nil, err, true
		}
		statuses, err := e.gitProvider.submoduleStatuses(ctx, snapshot.Content, submodules)
		if err != nil {
			return nil, err, false
		}
		warnings = append(warnings, e.gitWarnings(ctx, snapshot)...)
		repository, branches := e.rootRepository(ctx)
		if warning := rootRepositoryWarning(repository); warning != nil {
			warnings = append(warnings, warning)
		}
		if len(warnings) > 0 {
			snapshot = snapshot.WithWarnings(warnings)
		}
		if len(populations) > 0 {
			snapshot = snapshot.WithSeeds(populations)
		}
		if len(statuses) > 0 {
			snapshot = snapshot.WithSubmoduleStatuses(statuses)
		}
		if repository != nil {
			snapshot = snapshot.WithRepository(repository, branches)
		}
	}

	// Success.
	return snapshot, nil, false
}

// lockAndScan performs the scan for Scan, acquiring the scan lock for its
// duration. It has the same return values as Scan.
func (e *endpoint) lockAndScan(ctx context.Context, full bool) (*core.Snapshot, error, bool) {
	// Grab the scan lock and defer its release. If lock acquisition is
	// preempted, then the controller has cancelled the request.
	if !e.lockScanLock(ctx) {
		return nil, fmt.Errorf("scan cancelled: %w", context.Canceled), false
	}
	defer e.unlockScanLock()

	// Before attempting to perform a scan, check for any cache write errors
	// that may have occurred during background cache writes. If we see any
	// error, then we skip scanning and report them here.
	if e.cacheWriteError != nil {
		return nil, fmt.Errorf("unable to save cache to disk: %w", e.cacheWriteError), false
	}

	// Perform a scan.
	//
	// We check to see if we can accelerate the scanning process by using
	// information from a background watching Goroutine. For recursive watching,
	// this means performing a re-scan using a baseline and a set of re-check
	// paths. For poll-based watching, this just means re-using the last scan,
	// so no action is needed here. If acceleration isn't available (due to the
	// state of the watcher or because it's disallowed on the endpoint), then we
	// just perform a full (warm) scan. We also avoid acceleration in the event
	// that a full scan has been explicitly requested, but we don't make any
	// change to the state of acceleration availability, because performing a
	// full warm scan will only improve the accuracy of the baseline (most
	// recent) snapshot, so acceleration will still work.
	//
	// If we see any error while scanning, we just have to assume that it's due
	// to concurrent modifications and suggest a retry. In the case of
	// accelerated scanning with recursive watching, there's no need to disable
	// acceleration on failure so long as the watch is still established (and if
	// it's not, that will handled elsewhere).
	//
	// In Git mode, a change to a rule file can affect the ignore status of any
	// content beneath its directory, but an accelerated scan only re-evaluates
	// content along the re-check paths, and it would reuse the entries (and
	// thus the decisions) of other directories from the baseline. In that case,
	// we perform a full scan instead, using the same error handling. Since the
	// resulting snapshot accounts for the re-check paths, they're reset as
	// usual. The same applies to a change to the exclude file of a repository
	// whose Git directory is outside of the root (such as when the root is a
	// linked worktree), or to whether or not a directory is the top level of a
	// repository, which the watcher can't report, so we check what the
	// repositories found by earlier scans contribute directly. A directory that
	// those scans didn't find to have a ".git" entry, but which now has one, is
	// noticed by the accelerated scan itself, if it re-checks the directory
	// (see scan and gitEntryChanged).
	if e.accelerate && !full {
		if e.watchMode == reifiedWatchModeRecursive {
			e.logger.Debug("Performing accelerated scan with", len(e.recheckPaths), "recheck paths")
			baseline, recheckPaths := e.snapshot, e.recheckPaths
			if e.gitMode && (containsGitRulePath(recheckPaths) || e.gitRepositories.Changed()) {
				e.logger.Debug("Ignore rules changed, performing full scan")
				baseline, recheckPaths = nil, nil
			}
			if err := e.scan(ctx, baseline, recheckPaths); err != nil {
				return nil, err, !errors.Is(err, core.ErrScanCancelled)
			} else {
				e.recheckPaths = make(map[string]bool)
			}
		} else {
			e.logger.Debug("Performing accelerated scan with existing snapshot")
		}
	} else {
		e.logger.Debug("Performing full scan")
		if err := e.scan(ctx, nil, nil); err != nil {
			return nil, err, true
		}
	}

	// Verify that we haven't exceeded the maximum entry count.
	// TODO: Do we actually want to enforce this count in the scan operation so
	// that we don't hold those entries in memory? Right now this is mostly
	// concerned with avoiding transmission of the entries over the wire.
	if e.lastScanEntryCount > e.maximumEntryCount {
		e.logger.Debugf("Scan count (%d) exceeded maximum allowed entry count (%d)",
			e.lastScanEntryCount, e.maximumEntryCount,
		)
		return nil, errors.New("exceeded allowed entry count"), true
	}

	// Update call states.
	e.scannedSinceLastStageCall = true
	e.scannedSinceLastTransitionCall = true

	// Store the values corresponding to the snapshot that we'll return.
	e.lastReturnedScanCache = e.cache
	e.lastReturnedScanSnapshotDecomposesUnicode = e.snapshot.DecomposesUnicode
	e.lastReturnedScanEntryCount = e.lastScanEntryCount

	// Success.
	return e.snapshot, nil, false
}

// stageFromRoot attempts to perform staging from local files by using a reverse
// lookup map.
func (e *endpoint) stageFromRoot(
	path string,
	digest []byte,
	reverseLookupMap *core.ReverseLookupMap,
	opener *filesystem.Opener,
) bool {
	// See if we can find a path within the root that has a matching digest.
	sourcePath, sourcePathOk := reverseLookupMap.Lookup(digest)
	if !sourcePathOk {
		return false
	}

	// Open the source file and defer its closure.
	source, _, err := opener.OpenFile(sourcePath)
	if err != nil {
		return false
	}
	defer source.Close()

	// Create a staging sink. We explicitly manage its closure below.
	sink, err := e.stager.Sink(path)
	if err != nil {
		return false
	}

	// Copy data to the sink and close it, then check for copy errors.
	_, err = io.Copy(sink, source)
	sink.Close()
	if err != nil {
		return false
	}

	// Verify that everything staged correctly, ensuring that the source file
	// wasn't modified during the copy operation.
	success, _ := e.stager.Contains(path, digest)
	return success
}

// Stage implements the Stage method for local endpoints.
func (e *endpoint) Stage(paths []string, digests [][]byte) ([]string, []*rsync.Signature, rsync.Receiver, error) {
	// If we're in a read-only mode, we shouldn't be staging files.
	if e.readOnly {
		return nil, nil, nil, errors.New("endpoint is in read-only mode")
	}

	// Validate argument lengths and bail if there's nothing to stage.
	if len(paths) != len(digests) {
		return nil, nil, nil, errors.New("path count does not match digest count")
	} else if len(paths) == 0 {
		return nil, nil, nil, nil
	}

	// Verify that we've performed a scan since the last staging operation. If
	// we haven't, then the controller is either malfunctioning or malicious,
	// and it doesn't get to cause any of the work below.
	if !e.scannedSinceLastStageCall {
		return nil, nil, nil, errors.New("multiple staging operations performed without scan")
	}
	e.scannedSinceLastStageCall = false

	// In Git mode, don't transfer files that this endpoint won't write, either
	// because its own rules exclude them or because they can't be evaluated,
	// including those for paths that don't exist yet. Transition reports these
	// paths, one by one, and this mustn't fail for them, because that would end
	// the synchronization cycle for every other path. This doesn't require the
	// scan lock, which watching Goroutines shouldn't have to wait for while
	// rule files are read.
	if e.gitMode {
		ignorer := gitignore.NewIgnorer(e.root, e.ignorer)
		var receivablePaths []string
		var receivableDigests [][]byte
		for p, path := range paths {
			if gitReceivableFile(ignorer, path) {
				receivablePaths = append(receivablePaths, path)
				receivableDigests = append(receivableDigests, digests[p])
			}
		}
		paths, digests = receivablePaths, receivableDigests
	}

	// Verify that the number of paths to stage doesn't exceed the maximum
	// number of allowed entries. Each staged path becomes a file entry, so a
	// set of changes that requires staging more paths than that can never be
	// applied. In Git mode, we only count the paths that remain after
	// filtering, because the others will never be entries here. This doesn't
	// give a controller that provides too many paths anything that it couldn't
	// get by providing them over several cycles: filtering only reads rule
	// files, and nothing has been staged or prepared for staging at this point.
	//
	// We don't check the number of paths against the capacity remaining after
	// the last scan, because staged paths don't necessarily correspond to new
	// entries: they also include content updates to existing files, and the
	// changes that require them may remove other entries (e.g. by deleting one
	// file and creating another in the same synchronization cycle). We're only
	// provided with paths and digests, so we can't compute the resulting entry
	// count here. Instead, Transition enforces the maximum for each change (in
	// Git mode, for the part of it that may be written): it applies changes
	// that can't increase the entry count first, then admits the remaining
	// changes only while the resulting entry count stays within the maximum,
	// and reports a problem for each change that it refuses. The stager is
	// finalized either way, so refused changes don't leave staged files behind,
	// and they're staged again in a later synchronization cycle.
	if e.maximumEntryCount != 0 && uint64(len(paths)) > e.maximumEntryCount {
		return nil, nil, nil, errors.New("staging would exceed allowed entry count")
	}

	// Generate a reverse lookup map from the cache, which we'll use shortly to
	// detect renames and copies. This requires the scan lock.
	e.lockScanLock(context.Background())
	reverseLookupMap, err := e.cache.GenerateReverseLookupMap()
	e.unlockScanLock()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("unable to generate reverse lookup map: %w", err)
	}

	// Inform the stager that we're about to begin staging and transition
	// operations.
	if err := e.stager.Initialize(); err != nil {
		return nil, nil, nil, fmt.Errorf("unable to initialize stager: %w", err)
	}

	// Create an opener that we can use file opening and defer its closure. We
	// can't cache this across synchronization cycles since its path references
	// may become invalidated or may prevent modifications.
	opener := filesystem.NewOpener(e.root)
	defer opener.Close()

	// Filter the path list by looking for files that we can source locally.
	//
	// First, check if the content can be provided from the stager, which
	// indicates that a previous staging operation was interrupted.
	//
	// Second, use a reverse lookup map (generated from the cache) and see if we
	// can find (and stage) any files locally, which indicates that a file has
	// been copied or renamed.
	//
	// If we manage to handle all files, then we can abort staging.
	filteredPaths := paths[:0]
	for p, path := range paths {
		digest := digests[p]
		if available, err := e.stager.Contains(path, digest); err != nil {
			return nil, nil, nil, fmt.Errorf("unable to query file staging status: %w", err)
		} else if available {
			continue
		} else if e.stageFromRoot(path, digest, reverseLookupMap, opener) {
			continue
		} else {
			filteredPaths = append(filteredPaths, path)
		}
	}
	if len(filteredPaths) == 0 {
		return nil, nil, nil, nil
	}

	// Create an rsync engine.
	engine := rsync.NewEngine()

	// Compute signatures for each of the unstaged paths. For paths that don't
	// exist or that can't be read, just use an empty signature, which means to
	// expect/use an empty base when deltifying/patching.
	//
	// If the root doesn't exist or doesn't contain any files, then we can just
	// use an empty signature straight away.
	rootExistsAndHasFileContents := reverseLookupMap.Length() > 0
	emptySignature := &rsync.Signature{}
	signatures := make([]*rsync.Signature, len(filteredPaths))
	for p, path := range filteredPaths {
		if !rootExistsAndHasFileContents {
			signatures[p] = emptySignature
		} else if base, _, err := opener.OpenFile(path); err != nil {
			signatures[p] = emptySignature
		} else if signature, err := engine.Signature(base, 0); err != nil {
			base.Close()
			signatures[p] = emptySignature
		} else {
			base.Close()
			signatures[p] = signature
		}
	}

	// Create a receiver.
	receiver, err := rsync.NewReceiver(e.root, filteredPaths, signatures, e.stager)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("unable to create rsync receiver: %w", err)
	}

	// Done.
	return filteredPaths, signatures, receiver, nil
}

// Supply implements the supply method for local endpoints.
func (e *endpoint) Supply(paths []string, signatures []*rsync.Signature, receiver rsync.Receiver) error {
	return rsync.Transmit(e.root, paths, signatures, receiver)
}

// transition performs transitions on the synchronization root using the
// endpoint's transition parameters. It returns the results of core.Transition.
// In Git mode, the transitions must be limited to what the endpoint may write
// (see applyTransitions), and the number of entries by which populations may
// exceed what the transitions request has to be specified (see
// core.TransitionGitMode). It doesn't require the scan lock (see Transition).
func (e *endpoint) transition(ctx context.Context, transitions []*core.Change, populationAllowance uint64) ([]*core.Entry, []*core.Problem, bool) {
	if e.gitMode {
		return core.TransitionGitMode(
			ctx,
			e.root,
			transitions,
			e.lastReturnedScanCache,
			e.transitionHasher,
			e.symbolicLinkMode,
			e.defaultFileMode,
			e.defaultDirectoryMode,
			e.defaultOwnership,
			e.lastReturnedScanSnapshotDecomposesUnicode,
			e.stager,
			e.gitProvider,
			populationAllowance,
		)
	}
	return core.Transition(
		ctx,
		e.root,
		transitions,
		e.lastReturnedScanCache,
		e.transitionHasher,
		e.symbolicLinkMode,
		e.defaultFileMode,
		e.defaultDirectoryMode,
		e.defaultOwnership,
		e.lastReturnedScanSnapshotDecomposesUnicode,
		e.stager,
	)
}

// transitionWithinMaximumEntryCount performs transitions on the
// synchronization root while ensuring that they don't raise the root's entry
// count above the maximum number of allowed entries, refusing any transition
// that could. The specified entry count is the root's entry count before the
// transitions, which must be at least the total number of entries that the
// transitions remove. Like core.Transition, it returns results in the order of
// the transitions, problems, and whether or not the stager was missing files.
// It doesn't require the scan lock (see Transition).
//
// In Git mode, the new content of these transitions is what the endpoint would
// actually write (see applyTransitions), so that's what this function counts,
// classifies, and charges. Transitions that were refused as a whole aren't
// among them, and thus their old content simply stays part of the entry count.
//
// core.Transition handles each transition either by swapping file contents in
// place or by removing the old content at its path and, only if that removal
// succeeds, creating the new content. If it fails partway through, then the
// result is part of the old or new content. Thus, a transition leaves at most
// as many entries at its path as the larger of its old and new content,
// whether or not it succeeds. Transitions whose new content doesn't have more
// entries than their old content (e.g. deletions, file content updates, and
// replacements with smaller content) therefore can't raise the entry count,
// so we perform them first and without restriction. We then compute the
// resulting entry count from their results, which accounts for removals that
// failed (e.g. due to modifications since the last scan), and admit the
// remaining transitions only while the entry count that would result if they
// all succeeded remains within the maximum.
//
// The exception to the bound above is a population of a submodule, which
// leaves what its clone contains, however many entries that is. Thus, each
// phase allows populations to exceed what they were charged for by the room
// that remains beneath the maximum (see core.TransitionGitMode). For the first
// phase, that's computed from the entry count before the transitions, which
// still includes everything that they remove, and for the second phase, it's
// what the admitted transitions leave. Since the entry count is recomputed
// from the results of the first phase, what its populations add counts against
// the transitions of the second.
func (e *endpoint) transitionWithinMaximumEntryCount(
	ctx context.Context,
	transitions []*core.Change,
	entryCount uint64,
) ([]*core.Entry, []*core.Problem, bool) {
	// Split transitions into those that can't raise the entry count and those
	// that can, preserving their relative order and recording their original
	// indices so that we can place their results.
	var nonIncreasing, increasing []*core.Change
	var nonIncreasingIndices, increasingIndices []int
	for t, transition := range transitions {
		if transition.New.Count() <= transition.Old.Count() {
			nonIncreasing = append(nonIncreasing, transition)
			nonIncreasingIndices = append(nonIncreasingIndices, t)
		} else {
			increasing = append(increasing, transition)
			increasingIndices = append(increasingIndices, t)
		}
	}

	// Set up results.
	results := make([]*core.Entry, len(transitions))
	var problems []*core.Problem
	var stagerMissingFiles bool

	// Perform the transitions that can't raise the entry count and update the
	// entry count to reflect their results. We subtract the entries that they
	// were expected to remove before adding the entries that they left in
	// place, which can't underflow because the entry count covers all of the
	// entries that the transitions remove.
	if len(nonIncreasing) > 0 {
		phaseResults, phaseProblems, phaseMissingFiles := e.transition(ctx, nonIncreasing, e.remainingEntryCount(entryCount))
		for r, result := range phaseResults {
			results[nonIncreasingIndices[r]] = result
		}
		problems = append(problems, phaseProblems...)
		stagerMissingFiles = phaseMissingFiles
		for _, transition := range nonIncreasing {
			entryCount -= transition.Old.Count()
		}
		for _, result := range phaseResults {
			entryCount += result.Count()
		}
	}

	// Admit the transitions that can raise the entry count in their original
	// order, so long as the entry count remains within the maximum, charging
	// each admitted transition for the full amount by which it can increase the
	// entry count. A refused transition leaves its old content in place and
	// gets a problem of its own, but it doesn't prevent smaller transitions
	// that follow it from being admitted. Like any other transition that fails,
	// it will be staged and attempted again in a later synchronization cycle.
	// We formulate the comparison so that it can't overflow, even if the entry
	// count already exceeds the maximum (which can happen if a background scan
	// has observed new content since the scan used by the controller).
	var admitted []*core.Change
	var admittedIndices []int
	var refusals []*core.Problem
	for i, transition := range increasing {
		increase := transition.New.Count() - transition.Old.Count()
		if entryCount > e.maximumEntryCount || increase > e.maximumEntryCount-entryCount {
			results[increasingIndices[i]] = transition.Old
			refusals = append(refusals, &core.Problem{
				Path:  transition.Path,
				Error: "applying change would exceed allowed entry count",
			})
			continue
		}
		entryCount += increase
		admitted = append(admitted, transition)
		admittedIndices = append(admittedIndices, increasingIndices[i])
	}

	// Perform the admitted transitions.
	if len(admitted) > 0 {
		phaseResults, phaseProblems, phaseMissingFiles := e.transition(ctx, admitted, e.remainingEntryCount(entryCount))
		for r, result := range phaseResults {
			results[admittedIndices[r]] = result
		}
		problems = append(problems, phaseProblems...)
		stagerMissingFiles = stagerMissingFiles || phaseMissingFiles
	}

	// Record problems for refused transitions.
	problems = append(problems, refusals...)

	// Done.
	return results, problems, stagerMissingFiles
}

// remainingEntryCount returns the number of entries that can be added to the
// root without exceeding the maximum entry count, given its entry count. Like
// applyTransitions, it treats a maximum of zero as no maximum.
func (e *endpoint) remainingEntryCount(entryCount uint64) uint64 {
	if e.maximumEntryCount == 0 {
		return math.MaxUint64
	} else if entryCount >= e.maximumEntryCount {
		return 0
	}
	return e.maximumEntryCount - entryCount
}

// applyTransitions determines what to apply for each of the transitions and
// applies it, keeping the root within the maximum number of allowed entries.
// The specified entry count is the root's entry count before the transitions,
// which must be at least the total number of entries that the transitions
// remove. Like core.Transition, it returns one result for each transition, in
// the order of the transitions, problems, and whether or not the stager was
// missing files. It doesn't require the scan lock (see Transition).
func (e *endpoint) applyTransitions(
	ctx context.Context,
	transitions []*core.Change,
	entryCount uint64,
) ([]*core.Entry, []*core.Problem, bool) {
	// In Git mode, limit the changes to what this endpoint may write according
	// to its rules as they are now, before anything on disk changes, so that a
	// refused change's old content stays in place. Pruning comes before any
	// counting, so that everything below only considers what would actually be
	// written, and it only happens once, with a single pruner, so that the
	// phases of transitionWithinMaximumEntryCount all use the same rules and
	// can't report an excluded path more than once.
	applicable := transitions
	var pruned []*core.Change
	var problems []*core.Problem
	if e.gitMode {
		pruned, problems = pruneGitTransitions(gitignore.NewIgnorer(e.root, e.ignorer), transitions)
		applicable = make([]*core.Change, 0, len(pruned))
		for _, change := range pruned {
			if change != nil {
				applicable = append(applicable, change)
			}
		}
	}

	// Compute the sum of the amounts by which the changes might increase the
	// entry count (see transitionWithinMaximumEntryCount). As in Transition, we
	// don't worry too much about overflow here for the same reasons as in
	// Entry.Count.
	var maximumIncrease uint64
	for _, change := range applicable {
		if removed, created := change.Old.Count(), change.New.Count(); created > removed {
			maximumIncrease += created - removed
		}
	}

	// Determine whether or not we need to restrict changes to keep the entry
	// count within the maximum number of allowed entries. If the entry count
	// can accommodate the sum of the increases computed above, then the changes
	// can't exceed the maximum (even if every removal fails), and we can
	// perform them as requested, which in practice is always the case at the
	// default maximum. Otherwise, we have to enforce the maximum on a
	// per-change basis, taking into account what the changes actually change on
	// disk.
	restrict := e.maximumEntryCount != 0 &&
		(entryCount > e.maximumEntryCount ||
			maximumIncrease > e.maximumEntryCount-entryCount)

	// Perform the changes. If they aren't restricted, then populations may
	// exceed what they request by whatever remains beneath the maximum once all
	// of the changes have succeeded (see transitionWithinMaximumEntryCount).
	var results []*core.Entry
	var transitionProblems []*core.Problem
	var stagerMissingFiles bool
	if restrict {
		results, transitionProblems, stagerMissingFiles = e.transitionWithinMaximumEntryCount(
			ctx, applicable, entryCount,
		)
	} else {
		results, transitionProblems, stagerMissingFiles = e.transition(
			ctx, applicable, e.remainingEntryCount(entryCount+maximumIncrease),
		)
	}
	problems = append(problems, transitionProblems...)

	// In Git mode, there has to be a result for each of the original
	// transitions, and we only have one for each applicable change, in the same
	// order. A transition that was refused as a whole leaves its old content in
	// place.
	if e.gitMode {
		applied := results
		results = make([]*core.Entry, len(transitions))
		for t, change := range pruned {
			if change == nil {
				results[t] = transitions[t].Old
			} else {
				results[t], applied = applied[0], applied[1:]
			}
		}
	}

	// Done.
	return results, problems, stagerMissingFiles
}

// Transition implements the Transition method for local endpoints.
func (e *endpoint) Transition(ctx context.Context, transitions []*core.Change) ([]*core.Entry, []*core.Problem, bool, error) {
	// If we're in a read-only mode, we shouldn't be performing transitions.
	if e.readOnly {
		return nil, nil, false, errors.New("endpoint is in read-only mode")
	}

	// Grab the scan lock and defer its release.
	e.lockScanLock(context.Background())
	defer e.unlockScanLock()

	// Verify that we've performed a scan since the last transition operation,
	// that way our count checks are valid. If we haven't, then the controller
	// is either malfunctioning or malicious.
	if !e.scannedSinceLastTransitionCall {
		return nil, nil, false, errors.New("multiple transition operations performed without scan")
	}
	e.scannedSinceLastTransitionCall = false

	// Grab the entry count of the snapshot that resulted in these transitions.
	// We don't use lastScanEntryCount because background scans may have updated
	// it since that snapshot was returned (e.g. after content was removed),
	// whereas the transitions' old content is relative to that snapshot.
	lastScanEntryCount := e.lastReturnedScanEntryCount

	// Verify that the transitions don't remove more entries than existed in
	// that snapshot. Transitions apply to disjoint paths and remove (at most)
	// the content that they expect to find there, so the entries that they
	// remove can't outnumber the snapshot's entries unless the controller is
	// malfunctioning. This also guarantees that the entry count computations in
	// transitionWithinMaximumEntryCount can't underflow, since it's only ever
	// given some of these transitions, with the same old content. We validate
	// all of them, without regard for what the endpoint would refuse in Git
	// mode, and before reading any rules, since old content doesn't depend on
	// those. Again, we don't worry too much about overflow here for the same
	// reasons as in Entry.Count.
	var removedEntryCount uint64
	for _, transition := range transitions {
		removedEntryCount += transition.Old.Count()
	}
	if removedEntryCount > lastScanEntryCount {
		return nil, nil, false, errors.New("transition requires removing more entries than exist")
	}

	// Perform the transition. We release the scan lock around this operation
	// because we want watching Goroutines to be able to pick up events, or at
	// least be able to handle them. If we held scan lock, there's a good chance
	// that the underlying watchers would overflow while they waited for event
	// paths to be handled. Note that we don't need to hold the scan lock to
	// read lastReturnedScanCache and lastReturnedScanSnapshotDecomposesUnicode
	// because these aren't updated concurrently and thus don't fall under the
	// scope of the scan lock.
	e.unlockScanLock()
	results, problems, stagerMissingFiles := e.applyTransitions(ctx, transitions, lastScanEntryCount)
	e.lockScanLock(context.Background())

	// Determine whether or not the transition made any changes on disk.
	var transitionMadeChanges bool
	for r, result := range results {
		if !result.Equal(transitions[r].Old, true) {
			transitionMadeChanges = true
			break
		}
	}

	// If we're using recursive watching and we made any changes to disk, then
	// send a signal to trigger watch establishment (if needed), because if no
	// watch is currently established due to the synchronization root not having
	// existed, then there's a high likelihood that we just created it.
	if e.watchMode == reifiedWatchModeRecursive && transitionMadeChanges {
		select {
		case e.recursiveWatchRetryEstablish <- struct{}{}:
		default:
		}
	}

	// Ensure that accelerated scanning doesn't return a stale (pre-transition)
	// snapshot. This is critical, especially in the case of poll-based watching
	// (where it has a high chance of occurring), because it leads to the
	// pathologically bad case of a pre-transition snapshot being returned by
	// the next call to Scan, which will cause the controller will perform an
	// inversion (on the opposite endpoint) of the transitions that were just
	// applied here. In the case of recursive watching, we just need to ensure
	// that any modified paths get put into the re-check path list, because
	// there could be a delay in the OS reporting the modifications, or a delay
	// in the watching Goroutine detecting and handling failure, and thus Scan
	// could acquire the scan lock before recheck paths are appropriately
	// updated or acceleration is disabled due to failure. In the case of
	// poll-based watching, we just need to disable accelerated scanning, which
	// will be automatically re-enabled on the next polling operation. If
	// filesystem watching is disabled, then so is acceleration, and thus
	// there's no way that a stale scan could be returned. Note that, in the
	// recurisve watching case, we only need to include transition roots because
	// transition operations will always change the root type and thus scanning
	// will see any potential content changes. Also, we don't need to worry
	// about delayed watcher failure reporting due to external (non-transition)
	// changes because those won't be exact inversions of the operations that
	// we're applying here. That type of failure is unavoidable anyway, but
	// still guarded against by Transition's just-in-time modification checks.
	if e.accelerate && transitionMadeChanges {
		if e.watchMode == reifiedWatchModePoll {
			e.accelerate = false
		} else if e.watchMode == reifiedWatchModeRecursive {
			for _, transition := range transitions {
				e.recheckPaths[transition.Path] = true
			}
		}
	}

	// If we're using poll-based watching, then strobe the poll signal if
	// Transition made any changes on disk. This is necessary to work around
	// cases where some other mechanism rapidly (and fully) inverts changes, in
	// which case the pre-Transition and post-Transition scans will look the
	// same to the poll-based watching Goroutine and the inversion operation
	// (which should be reported back to the controller) won't be caught. This
	// is unrelated to the stale scan inversion issue mentioned above - in this
	// case the problem is that the changes are seen, but no polling event is
	// ever generated because the polling Goroutine doesn't know what the
	// controller expects the disk to look like - it just knows that nothing has
	// changed between now and some previous point in time.
	//
	// An example of this is when a new file is propagated but then removed by
	// the user before the next poll-based scan. In this case, the polling scan
	// looks the same before and after Transition, and no polling event will be
	// generated if we don't do it here. It's important that we only do this if
	// on-disk changes were actually applied, otherwise we'll drive a feedback
	// loop when problems are encountered for changes that can never be fully
	// applied.
	if e.watchMode == reifiedWatchModePoll && transitionMadeChanges {
		e.pollSignal.Strobe()
	}

	// Finalize the stager, which will also wipe the staging directory. We don't
	// monitor for errors here, because we need to return the results and
	// problems no matter what, but if there's something weird going on with the
	// filesystem, we'll see it the next time we scan or stage.
	//
	// TODO: If we see a large number of problems, should we avoid wiping the
	// staging directory? It could be due to an easily correctable error, at
	// which point you wouldn't want to restage if you're talking about lots of
	// files.
	e.stager.Finalize()

	// Done.
	return results, problems, stagerMissingFiles, nil
}

// Shutdown implements the Shutdown method for local endpoints.
func (e *endpoint) Shutdown() error {
	// Remove the registration of the content that the endpoint synchronizes.
	if e.scope != nil {
		e.scope.Close()
	}

	// Signal background worker Goroutines to terminate.
	e.workerCancel()

	// Wait for background worker Goroutines to terminate.
	<-e.saveCacheDone
	<-e.watchDone
	if e.gitFetcherDone != nil {
		<-e.gitFetcherDone
	}

	// Stop receiving objects for the repository at the root, if that's still
	// in progress.
	e.abandonRepositoryReceiver()

	// Terminate the polling coalescer.
	e.pollSignal.Terminate()

	// Done.
	return nil
}
