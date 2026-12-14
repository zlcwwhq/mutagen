package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/pflag"
)

// usage is the usage summary printed before the option list. It's kept short
// and covers running commands, which is all that most invocations need, so
// that people and agents unfamiliar with remote can read it in full. Details
// are left to help topics.
const usage = `Usage: remote [options] <command> [<args>...]
       remote [options] --script <file>|- [<args>...]
       remote [options] --flush | --diff [<path>...] | --pull <path>...
       remote [options] --jobs | --wait <id> | --kill <id>
       remote --nodes [--json] | --ignores [<path>...] | --help <topic>

Run on a destination node in the corresponding directory.
Use --nodes to discover targets and --node NAME when there is more than one,
unless the center of a star is meant, which its other nodes select if omitted.
Synchronize before and after; forward stdin, stdout, stderr, and exit status.
Options precede the command. No terminal is allocated.

Examples:
  remote pytest -x tests/
  remote sh -c 'make && ./bin/app'       (expand shell syntax remotely)
  remote -e CONDA_ENV=torch python train.py
  remote --detach --log train.log python train.py
  remote --wait <id> --follow           (watch a detached job)
Your shell expands variables, globs, and ~ first; quote remote expressions.

Exit status: command/job status, or 125 for remote's input/operation failures,
  255 connection/protocol failure or unreachable node, 124 timeout,
  126 unable to start, 127 command not found, 128+N signal.
  --diff: 0 identical, 1 different. --ignores: 0 synchronized, 1 ignored.

Options:
`

// helpTopics are the topics shown by remote --help <topic>, in the order in
// which they're listed.
var helpTopics = []struct {
	// name is the topic name.
	name string
	// summary describes the topic in the topic list.
	summary string
	// text is the topic's help text.
	text string
}{
	{"nodes", "node discovery, target selection, and stars", `Usage: remote --nodes [--json]
       remote --node NAME [options] <command> [<args>...]

A node is a workspace. --nodes asks the daemon which nodes the current
workspace can reach, including paused or disconnected ones. It marks the
current node and a star's center, and shows each node's configured host and
root, the synchronization mode of the edge to it, and the center that it's
reached through, if any. This is read-only: it neither synchronizes files nor
executes commands. Available means that the node executes commands and the
edge to it is connected, not that it's conflict-free. Operations on a node
whose session's remote setting disables execution there, such as a star node
with remote: false, fail with 125.

  - A project's star names its nodes. Its center is joined to every other
    node by its own synchronization pair, called an edge, so the center
    reaches every node over its edge, while every other node reaches the
    center over its own edge, and each other node through the center, over
    both nodes' edges. An ordinary pair has nodes alpha and beta.
  - Omit --node only at a star's non-center node, whose default is the
    center, or when there is exactly one other node; an offline node still
    counts. Creation order and availability never choose among several
    targets. Repeat --node for later operations on the node, such as --wait
    and --kill for a detached job; the commands that remote suggests include
    it.
  - The current directory identifies the source workspace. A star's edges
    share the center's root; independent pairs sharing a root are ambiguous
    and should be declared as one star. Outside every root, explicit --node
    (or --nodes) requires one unambiguous source workspace on this system;
    commands then use the destination root and skip its prologue.
  - --session, -s, --sessions, and MUTAGEN_REMOTE_SESSION are deprecated and
    produce errors. Unset the environment variable, query --nodes, and select
    --node NAME. Session identifiers are internal synchronization handles.
  - Relative directories map from source root to target root. --cwd (-C)
    overrides the mapped directory; absolute and quoted ~ paths belong to the
    target system. Ignored directories (in Git mode, also those that .gitignore
    rules ignore) require an explicit --cwd, and ignored content isn't
    synchronized. --ignores without --node inspects local rules.
  - An operation on the center, or from it, crosses one edge, which is an
    ordinary pair session, and behaves as for a pair: commands, scripts,
    detached jobs, --flush, --no-flush, --pull, --diff, --ignores, and
    conflicts (see --help sync and --help conflicts). Conflicts produce
    warnings rather than preventing commands. Pausing, replacing, removing,
    or adding other nodes doesn't affect an operation, and no operation uses
    other edges: while a node's edge isn't connected at the center, such as
    while it reconnects, the node is unavailable from the center and
    operations on it fail with 255, so retry once it reconnects.
  - An operation from one non-center node on another crosses both of their
    edges, through the center: it synchronizes the submitting node's edge
    and then the destination's before a command, and the reverse after it
    (--flush without a command does both), and reports both edges'
    conflicts. Everything else works as above,
    except conflict listing and resolution, which belong to each edge and
    fail with 125 there: run them from the center or from the destination.
    One-way edges flow from the center only, so a one-way submitting node's
    changes don't reach the destination, and a one-way destination's don't
    come back.
  - Each non-center node's mode configures its own edge. One-way modes flow
    from the center to the node, so the node's changes, including files that
    commands write there, don't reach the center.
  - The daemon refuses star edges whose nodes overlap, including the center,
    that disagree with the star's other edges on the center or its endpoint,
    or whose node already has an edge. Sessions outside the star aren't
    checked; overlapping them behaves like overlapping pairs. If loaded edges
    disagree on the center's endpoint anyway, --nodes reports the star
    problem, and new operations from or through the center fail with 125
    until the star is repaired. Operations in progress, and operations of
    other nodes on the center, keep using their own edges. A terminated edge
    only removes its node.
  - Execution uses the target's remotePrologue or workspace override.
    MUTAGEN_REMOTE_NODE identifies the target and overrides submitted values.
    Use it in shared scripts: the center is alpha on every edge.

Any node can be the center, but only the center reaches every node over a
single edge, so put it where you usually work, such as where agents run. The
daemon relays every edge, so every endpoint must be reachable from the
daemon, which relays a center on another system as it relays a pair whose
endpoints are both remote. Each node's remote setting, including the
center's, decides whether it executes commands from the nodes that reach it,
and its remoteSubmit setting whether commands may be submitted from it. A
node reaches another if it may submit commands and the other executes them;
the settings of the center that a node reaches another through don't matter.
A node that executes none can still submit commands to nodes that do, and a
node that may not submit commands, or reaches no node that executes them,
doesn't connect for commands, so remote there finds no connected node (255).
star.remote explicitly enables execution on the nodes that don't set their
own, and star.remoteSubmit, which defaults to true, submission; prologues
come only from each node's remotePrologue, never from synchronization
defaults.
`},
	{"sync", "synchronization, ignored paths, --pull, and --diff", `Each operation synchronizes the pair sessions that it crosses, such as the edge
between a star's center and one of its nodes, or, between two other nodes of
a star, both of their edges, in the order that brings changes to where they're
needed:

  - The session is synchronized before and after the command. Failure to
    synchronize only produces a warning. Keep these synchronizations: without
    the first, a command can silently run outdated code, while an unneeded one
    only costs a rescan of both roots, which typically takes well under a
    second, but longer for very large trees and slow connections. --no-flush
    skips both, so use it only for commands that neither read nor write
    synchronized files, such as nvidia-smi or reading an ignored log; when
    unsure, synchronize. --flush without a command only synchronizes. --timeout
    includes the time spent synchronizing.
  - Synchronizations that take over 3 seconds show their progress on standard
    error: on a terminal, on a line updated in place, and otherwise only with
    --progress (such as for runs in the background or under a monitor), as
    remote: lines printed when the phase changes and every 10 seconds;
    --progress=false hides it. This includes the synchronizations of --wait,
    --diff, and conflict operations. A summary line then shows where the time
    went: scanning (both roots are rescanned in full), staging on alpha or
    beta (transferring changed files to that endpoint, with their count and
    approximate size), applying changes, and so on. Phases can repeat if the
    session was already synchronizing. If the daemon doesn't report progress,
    only the elapsed time is shown.
  - --detach synchronizes only before starting the job, and --wait only after
    the job ends. --jobs, --kill, --ignores, and --pull don't synchronize.
  - After synchronizing, remote warns about conflicts (files modified on both
    endpoints, which stay unsynchronized until resolved; see
    remote --help conflicts) and other content that couldn't be synchronized,
    such as because of permission errors. In Git mode, it also warns about
    content that isn't synchronized by design, separately from that (see
    below). Ignored paths are never synchronized and aren't reported.
  - Files that a detached job writes arrive through the session's regular
    synchronization, which remote --wait performs once the job ends, and
    remote --flush on demand.
  - Content written to ignored paths exists only on the endpoint that wrote
    it. remote --ignores lists the session's ignores, and
    remote --ignores <path>... shows whether each path is ignored, as the kind
    of entry that it is locally (exit status 1 if any is). Missing local paths
    are marked not present locally, with conditional file/directory results;
    either candidate being ignored gives status 1. Access failures are errors.
    remote --pull <path>... copies ignored files, directories, and links from the
    target node, which is selected as for commands before anything is copied,
    replacing local files that differ but never deleting local content. It
    refuses the root, paths that the session synchronizes, which
    synchronization updates instead, and directories with synchronized
    content beneath them. It never writes inside a .git entry, and only adds
    one where none exists locally, since repositories can't be merged file by
    file. Both options count a path as ignored only if the
    session ignores it in every Unicode normalization form, and, if symbolic
    links among its local parents lead elsewhere in the root, only if the
    session also ignores where they lead. --pull only follows links that the
    session ignores, and never one at the path itself, which a pulled file or
    link replaces.
  - In Git mode (git: enabled), the session also ignores what .gitignore
    files at every level and the root repository's .git/info/exclude ignore,
    which each endpoint reads from its own copy of the tree, case-sensitively
    (global excludes and files above the root don't count). The session's
    ignore patterns take precedence, so a pattern such as !.env synchronizes
    a file that a rule ignores. Entries named .git, files as well as
    directories, are never synchronized and can't be unignored, and neither
    are names that Windows or macOS treat as .git (such as .git. and git~1),
    which Git refuses to track. remote
    --ignores lists these sources and says which one ignores a path, and
    --pull copies what they ignore. A rule added later doesn't delete files
    that were synchronized. One-way-replica sessions keep what beta's rules
    ignored once a change of rules exposes it, and report a problem until
    it's deleted, identical to alpha's, or ignored again (such as in beta's
    .git/info/exclude). If a rule file can't be read, then its directory
    isn't synchronized until that's fixed, and --pull refuses to write there.
    An endpoint doesn't write a path that its own rules ignore, even if it
    doesn't have that path yet: remote warns, and the rest of the directory,
    including any .gitignore files, still arrives. Files that Git tracks but
    rules ignore aren't synchronized: remote warns and suggests the pattern
    that unignores them.
  - In Git mode, every endpoint has the root repository at the same commit
    and branch, so git works on each; tags, the index, stashes, and
    configuration stay per endpoint. An endpoint without .git
    at its root gets one (only beta, in one-way modes), with the other's
    history and origin URL, its files left as they are. When one endpoint
    commits, amends, resets, or switches branches, the other moves HEAD and
    its branch to that commit without touching files, keeping staged changes
    where Git can (otherwise it warns), and Mutagen copies the commits, so
    they needn't be pushed. HEAD stays, with a warning, while a rebase,
    merge, or other Git operation is in progress on either endpoint, or
    while the follower has a different branch of the same name. If both
    endpoints commit and neither commit contains the other, or they switch
    to different branches, remote
    --conflicts lists a repository conflict and files keep synchronizing;
    run git reset <other commit> on one endpoint (keeps files) and commit
    again. Two-way-resolved sessions follow alpha's commit, but only after
    the endpoints have agreed once.
  - In Git mode, the root repository's other branches are synchronized too:
    one that's created, committed to, moved, or deleted on one endpoint
    changes on the other (only on beta, in one-way modes), with its commits.
    Branches that match the session's ignore.branches patterns, such as
    local/*, stay where they are, and while one of them is checked out,
    HEAD isn't synchronized, with a warning. A branch that diverged is a
    conflict, which remote --conflicts lists: merge the other commit, or run
    git branch -f <branch> <commit> on one endpoint to give up its commits.
    A branch that's checked out in another worktree isn't changed there.
  - In Git mode, a nested repository with a commit checked out and an origin,
    such as a submodule, has its files synchronized like any directory's,
    uncommitted changes included, but not its .git, so branches, stashes, and
    unpushed commits stay on the endpoint that has them. Instead, the other
    endpoint follows the commit that one checks out, moving its detached HEAD
    without touching files; a commit that it lacks is fetched from origin in
    the background, and until it's pushed, HEAD stays behind with a warning.
    An endpoint without the repository gets a clone from origin (filled in
    with the other endpoint's changes and nested submodules by the following
    cycles, which flushes wait for), or a .git attached to its directory.
    Clones and fetches only use https, http, ssh, and git URLs, so a local
    path or file:// origin fails (transport 'file' not allowed). If both
    endpoints check out different commits, then two-way-safe sessions
    synchronize nothing in it and list a conflict until they agree,
    one-way-safe sessions synchronize its files but list a conflict for its
    commit, and two-way-resolved sessions follow alpha's commit and resolve
    files as usual. Once both have the same commit, a file that Git
    considers changed on only one endpoint propagates from it, and only a
    file changed on both is a conflict. Deleting it isn't synchronized:
    delete it on each endpoint. Other nested repositories are synchronized as
    directories without their .git. Inside a nested repository, as for Git
    run in it, only its own .gitignore files and exclude file apply; the
    rules above it only decide whether its directory is ignored. An endpoint
    where it has no .git applies the rules above it.
  - --pull preserves regular files' modification times, including files in
    directories, truncated to whole seconds, so copies are never newer than
    their sources. Times use the executing endpoint's clock; clock skew is
    preserved. Directory and link times and access/change times aren't
    preserved. Added and replaced files get default permissions (executable
    if the remote copy is). Identical contents with a changed mtime are
    atomically replaced, keeping local permissions but not hard links, owner,
    or extended attributes, and counted as metadata updated; repeated pulls
    leave identical files and times unchanged.
  - --pull also refuses paths that another session synchronizes, whether or
    not that session runs remote commands, but it only knows sessions whose
    endpoints on this system are connected and run by this version of
    Mutagen or a later one: it can't tell whether paused or reconnecting
    sessions, or sessions of earlier versions, synchronize a path.
  - remote --diff shows how the remote copies of the given paths, or of the
    conflicting files, differ from the local copies, as a unified diff
    (- local, + remote). For a single-file pair, use --node from outside
    its root. Large conflict reports may omit changes and say how many;
    specify paths to compare omitted files. --timeout also covers file reads.
`},
	{"environment", "environment variables and prologues", `  - Commands inherit the environment of the executing endpoint's Mutagen agent
    (or, on the daemon's system, of the daemon), which usually lacks
    interactive shell setup such as conda init. -e NAME=VALUE sets a variable;
    -e NAME forwards its local value. --env-file reads literal NAME=VALUE
    lines. Both can be repeated. Your shell expands -e PATH=$PATH locally.
  - /bin/sh sources .remote-prologue.sh in the executing endpoint's sync root
    if it exists, otherwise that endpoint's configured remotePrologue, before
    commands submitted from inside the root (even with --cwd). It sees -e
    variables, and the command is looked up with the PATH that it sets.
    --no-prologue skips both. The workspace script replaces the configured
    script; an empty file does nothing, and deleting it restores the
    configured default. Edits take effect on the next command that sees them,
    without a session restart. The file follows normal sync rules; ignored
    files, failed flushes, and --no-flush can leave the executing copy
    outdated. Scripts must use POSIX shell syntax and need no executable
    permission. Failure prevents execution (status 126); prologues aren't
    supported on Windows.
  - Commands and prologues receive MUTAGEN_REMOTE_ENDPOINT=alpha or beta,
    identifying the executing endpoint. Use it to branch in a shared script.
    This overrides inherited values and those passed with -e or --env-file,
    even with --no-prologue or when submitting from outside the root.
    Detached jobs also receive MUTAGEN_REMOTE_JOB, set to their ID.
    MUTAGEN_REMOTE_NODE is set likewise to the stable node name (alpha or
    beta for an ordinary pair); use it in star scripts, since a star's
    center is alpha on every edge and each other node is beta.

No terminal is allocated. Programs may buffer output or disable colors:
  remote -e PYTHONUNBUFFERED=1 python train.py
  remote python -u train.py
  remote stdbuf -oL <command>
The last example applies to programs using glibc stdio; programs managing their
own buffers may ignore it. Unbuffering reduces output delay. For colors, use
the target program's own force-color option; unbuffering doesn't enable them.

Example .remote-prologue.sh, activating a conda environment on beta only:
  case "$MUTAGEN_REMOTE_ENDPOINT" in
    beta) eval "$(~/miniconda3/bin/conda shell.posix hook)"
          conda activate "${CONDA_ENV:-base}" ;;
  esac
`},
	{"termination", "timeouts, interruptions, and lost connections", `--timeout takes seconds, or a duration with a unit, such as 10m or 1h30m.
remote's own input errors and operation failures exit with 125; read the
remote: diagnostic and correct the cause before retrying. Connection setup,
lost connections, protocol failures, and an unreachable node exit with 255.
An unknown node, a node that doesn't execute commands, or a star problem is
125. Commands and completed
jobs pass through their own statuses unchanged, including 125 and 255, so
status alone cannot always identify who failed. --diff/--ignores use 1 only for a result;
their failures follow the same 125/255 distinction. For batches, interruption
or timeout takes precedence over connection failures, then operation failures.

Commands are terminated when the timeout expires, when remote is interrupted,
and when the session stops synchronizing (such as when it's paused or reconnects, or the
daemon stops): their process group receives SIGTERM, then
SIGKILL 5 seconds later if any of it remains (on Windows, the command is killed
at once). If the session stops synchronizing, remote reports that the
connection to the executing endpoint was lost and exits with status 255,
without synchronizing afterwards; files that the command was writing may be
incomplete. Statuses 128+N mean that the command was killed by signal N.

remote waits for every process holding its output. Run commands that should
keep running after remote exits, or after the session stops synchronizing, as
detached jobs (see remote --help jobs), rather than in the background with
nohup.
`},
	{"scripts", "running shell code and other scripts with --script", `Usage: remote [options] --script <file>|- [<args>...]

--script runs a script instead of a command. remote reads it from a local file,
or from standard input for -, typically a here-document, whose contents your
shell passes unchanged if its delimiter is quoted:
  remote --script - --preset a <<'EOF'
  for seed in 1 2 3; do python train.py "$1" "$2" --seed "$seed"; done
  EOF

  - The opposite endpoint runs the script with the interpreter named by its #!
    line (such as #!/usr/bin/env python3), or with bash if it has none, looked
    up after the prologue is sourced. The arguments after the file, even ones
    that look like options, become the script's arguments ($1, $2, ...).
  - The script is copied to a temporary file there, which is removed when the
    script exits, so $0 doesn't name the original file. Run scripts that are
    in the synchronized directory with remote bash <path> instead.
  - With -, the script consumes standard input, so its commands receive none;
    with a file, input is forwarded as for commands. remote bash -s <<'EOF'
    also reads a script from standard input, but commands in it that read
    input then consume the rest of the script, and it can't run detached.
  - Scripts are limited to 512 KiB and aren't supported on Windows endpoints.
`},
	{"jobs", "detached jobs: --detach, --jobs, --wait, and --kill", `Usage: remote [options] --detach [--log <file>] <command> [<args>...]
       remote [options] --detach [--log <file>] --script <file>|- [<args>...]
       remote --jobs
       remote --wait <id> [--tail <lines>] [--follow] [--timeout <duration>]
              [--no-flush] [--progress]
       remote --kill <id> [--timeout <duration>] [--no-flush]

--detach synchronizes the session, starts the command (or script) as a detached
job on the opposite endpoint, prints the job's ID on standard output, and
exits:
  id=$(remote --detach --log train.log python train.py)
  remote --wait "$id" --follow          (print the log while waiting for it)
  remote --wait "$id" --tail 20 --timeout 5m
                                        (status 124 if it's still running)

  - Jobs keep running when remote exits and when the session stops
    synchronizing (such as when it's paused or reconnects, or the daemon
    stops), unlike other commands. They run in the directory and environment
    that other commands would, prologue included, in a new session and process
    group, with no standard input.
  - A job ends when its command exits. Processes that the command leaves
    running in the background aren't part of the job afterwards: remote --wait
    doesn't wait for them, and remote --kill doesn't terminate them. On Linux
    endpoints, remote --jobs, --wait, and --kill list those that remain in an
    ended job's process group, which remote -- kill PID... terminates; on
    other endpoints, they only report that the group may still have
    processes. Scripts that start background processes should wait for them.
  - Output goes to --log FILE (relative to the command's directory; absolute
    and ~ paths are on the opposite endpoint), which must be a regular file
    (truncated first) or a character device such as /dev/null, not a FIFO, or
    else to a log kept with the job's state in the Mutagen data directory
    there. remote warns if the session ignores the log, which then isn't
    synchronized (see remote --help sync).
  - remote --jobs lists the jobs started at the session's root on the opposite
    endpoint, newest first, with their state (running, exited N, killed N, or
    lost), running time, log, and command.
  - remote --wait ID waits for the job to end, synchronizes the session
    (unless --no-flush), and exits with the job's status. --timeout stops
    waiting (status 124) without affecting the job. If the connection to the
    executing endpoint is lost while waiting, remote retries for a minute. A
    job whose status couldn't be recorded, such as because it was killed with
    SIGKILL or its system restarted, is lost (status 125).
  - With --wait, --tail N prints the final N log lines to standard output
    after the job ends, or before exiting with status 124 if --timeout expires
    while it runs, including logs outside the root or in ignored paths. Zero
    prints nothing; negative counts are invalid. The tail is limited to the
    final 1 MiB; remote warns if this cuts the requested lines, possibly
    within a line. Missing, unreadable, or non-regular logs (such as /dev/null)
    cause a warning without changing the job's exit status. Log reads run no
    commands or prologues, and --no-flush still skips synchronization.
  - With --wait, --follow prints the log to standard output as it's written,
    unchanged (carriage returns included), from its beginning, or from its
    final N lines with --tail N (only new output with --tail 0). Once the job
    ends, the rest of its output is printed, and remote synchronizes and
    reports as it does without --follow, on a new line of standard error if
    the log ends within a line; what processes that the job left running
    write afterward isn't printed. If the connection is lost, remote resumes
    where it stopped. It warns if the log becomes shorter, such as when it's
    truncated, and then follows it from its beginning, or if another file
    replaced the log while the connection was lost, which it doesn't follow.
    Logs that can't be followed cause a warning as with --tail.
  - remote --kill ID terminates the job: its process group receives SIGTERM,
    then SIGKILL 5 seconds later if any of it remains, even if remote --kill
    is interrupted meanwhile. Repeating it while the job is being terminated
    doesn't send SIGTERM again. Processes that leave the group, such as
    daemons, aren't terminated. It doesn't synchronize; --no-flush is
    accepted but has no effect.
  - Job state is kept for 7 days after jobs end. Logs given with --log are
    never removed.
  - Jobs end with the system or container that runs them, and can end with the
    processes that run the session's endpoint there: for example, when the
    Mutagen daemon runs as a systemd service, stopping the service terminates
    the jobs that the daemon runs, and on systems where logind's
    KillUserProcesses is enabled, jobs on SSH endpoints end with the SSH
    connection.
  - --timeout can't be combined with --detach; run the command with timeout
    instead. Detached jobs aren't supported on Windows or AIX endpoints.
`},
	{"conflicts", "choosing or merging conflicting copies", `Usage: remote --conflicts [--json]
       remote --conflict-checkout [--base <file>] [--json] <path>...
       remote --conflict-apply [--take local|remote | --delete]
              [--executable true|false] [--json] <path>...
       remote --conflict-discard [--json] <path>...

Resolve conflicting files in two-way-safe and one-way-safe sessions.
For conflict checkout/apply/discard, local and remote mean the submitting
and opposite endpoints.

To keep one side (no checkout needed):
  remote --conflict-apply --take local app.go
  remote --conflict-apply --take remote app.go
This creates a checkout if none exists, then applies and verifies. Existing
workspaces retain their original copies; another endpoint's checkout refuses
this operation. --delete still requires an explicit checkout.

To merge both copies:
  remote --conflicts                    (list actual changes and checkout state)
  remote --conflict-checkout app.go     (download copies into a workspace)
  (edit and review the complete merged file printed by checkout)
  remote --conflict-apply app.go        (write both copies, then verify)

Stop writers on both endpoints until apply finishes. Apply refuses copies
changed since checkout; concurrent edits during apply can be overwritten.
Each conflict has one checkout, through one endpoint. A workspace on your
system may belong to someone else; only apply or discard your own checkouts.
Directories require manual resolution. Other supported types require --take.
In Git mode, root repositories whose commits diverged are listed as a
repository conflict, which only Git resolves: on one endpoint, git reset to
the other endpoint's commit (which keeps every file) and commit again.
Other branches that diverged are listed as well, with the commands that
resolve them: merge the other commit, or move one side's branch to it.
In Git mode, a submodule whose endpoints checked out different commits is
listed as one conflict, which only Git resolves: check out the same commit on
both endpoints, or delete the submodule on the endpoint to discard (beta, in
one-way-safe sessions), which then gets a clone of the other's commit.

Failed apply can leave a partial result: retry using the retained workspace.
If a copy changed or the conflict disappeared, inspect the current files and
workspace before discarding it. Successful apply and discard retain original
copies as backups. --json prints machine-readable results.
For --conflicts, the JSON result has an edges array with a single entry, which
names the edge's alpha and beta nodes and the listing's source and target, and
contains the listing.

See remote --help conflict-details for merge limitations, backup retention,
and recovery after changed copies, interruptions, or damaged workspaces.

Options:
`},
	{"conflict-details", "merge rules, backups, and recovery", `--take local|remote creates a checkout when none exists, under one local lock
held through apply and verification. It reuses its claim's write sequence;
existing workspaces use the usual validation and retries. Multi-path applies
share one synchronization before writing and one after. A side that the
listing says can't be taken, or --executable for copies that aren't both
files, is refused before checking out. Failed automatic apply keeps its
workspace for retry or manual merging; --delete never auto-checks out.

Listing summaries describe actual local/remote changes from the submitter's
perspective. Text lines describe at most 5 changes per side and count the
rest; oversized summaries also omit changes from JSON and count them. JSON
retains Path and adds LocalChanges, RemoteChanges, and ExcludedChanges;
internal checkout emits no separate result when --take applies a path. Failed
path results also carry ErrorKind (operation, connection, or timeout),
alongside Error.

  - remote --conflicts synchronizes, lists every conflict, how it can be
    resolved, and through which endpoint it's checked out, flags checked-out
    copies that changed since checkout and partially applied resolutions, and
    lists workspaces whose conflicts are no longer listed, with their
    locations: unfinished resolutions, and workspaces with nothing applied,
    whose conflicts were resolved some other way or ended by a change after
    checkout. Conflict operations accept several paths, with options before
    them.
  - remote --conflicts exits with status 0 whenever it produces a listing,
    with or without conflicts. If it has nothing to list, it prints
    "No conflicts.", unless content couldn't be synchronized, which can hide
    conflicts: it then warns about that content and prints "Conflicts can't be
    ruled out, because some content couldn't be synchronized (see the
    warnings).". Content that isn't synchronized by design doesn't affect
    this. --json lists both in Problems, and sets Warning for the latter.
  - Before checking out, stop anything that writes the conflicting paths on
    either endpoint, and leave them unchanged until apply finishes; changing
    them meanwhile isn't supported. Apply fails without writing a copy that
    changed before it ran, but can overwrite changes made while it runs. If
    they change anyway, stop whatever changed them, then discard the
    workspace and check out again. A change that ends the conflict (such as
    reverting or deleting one copy, so that synchronization copies the other
    over it) may leave one side's changes only in the workspace: compare the
    current file with its local and remote files before discarding it, and
    restore what's needed (on alpha in one-way-safe sessions, which never
    copy beta's changes to alpha). Each conflict is checked out once, through
    one endpoint, which alone can apply or discard it: checking it out again,
    through either endpoint, fails until then. A local checkout may be
    another agent's or the user's resolution in progress, so apply or discard
    only checkouts that you made.
  - --conflict-checkout downloads both complete copies into a workspace (in
    the Mutagen data directory) and prints their paths. For two files, it also
    looks for their common ancestor (the file that both endpoints last agreed
    on) in Git's HEAD commit and index, or in the file given with --base,
    verified by its digest. With it, checkout uses a text-based three-way merge
    model similar to Git's, comparing the ancestor and both current copies.
    Regions changed on one side or identically on both are merged; regions
    changed differently are marked with the local, base, and remote versions.
    Changes separated only by repeated lines (such as closing braces) are
    marked together, even if they look independent, since they can be aligned
    in several ways. Additional conservative checks may mark more conflicts
    than Git, and the results needn't match Git's. Without the ancestor, every
    region where the copies differ is marked. If consistency checks fail, every
    difference is marked, without the base version. Like Git, this model
    doesn't track editing operations, so even a merge without markers can
    misrepresent changes: lines removed and then restored look unchanged, a
    change made on both sides in different places can be kept twice, and moved
    lines, especially repeated ones, can be misplaced or kept too often or too
    rarely. Review the whole merged file against the copies and the ancestor
    before applying it, even if nothing is marked. Files too large to compare
    line by line or not valid UTF-8 are enclosed whole in one region, and
    binary copies get no merged file; checkout says which applies. Checkout
    fails if the copies changed since they were listed (the ancestor might not
    be theirs); check out again. To check out with --base after checking out
    without it, discard the workspace first. Conflicts involving directories
    require manual resolution; checkout and apply reject them.
  - For two files, --conflict-apply writes the merged file (or the copy chosen
    by --take, or deletion with --delete) to both copies, but refuses a merged
    file that still contains conflict markers, or one that's empty while
    neither copy is, which was probably truncated (such as by a command whose
    output was redirected to the file that it reads). For other conflicts
    (such as a symbolic link and a file), only --take is possible: it writes
    the copy taken, as checked out, to the other endpoint. Apply then
    synchronizes and checks that both copies match and no conflict or problem
    involves the path. The workspace, with the original copies, is then kept
    for 7 days (by the system clock, so a clock jump can delete it early) in
    case the resolution was wrong, as is one that --conflict-discard sets
    aside without changing either copy. Both release the checkout, so the
    conflict can be checked out again; --conflicts also releases checkouts
    whose workspaces are missing, such as after an interrupted checkout.
    Discard also sets aside a workspace that can't be read, which checkout
    and apply report.
  - Apply only replaces or deletes a copy that matches a checked-out copy
    (synchronization may copy one over the other), which the workspace keeps,
    or a result that it applied before, so it fails if either copy changed
    since checkout; then discard the workspace and check out again. Retry
    other failures rather than discarding, since a copy may already have the
    result, even if the conflict is no longer listed or the merged file was
    edited since. If nothing was applied and the conflict is no longer
    listed, apply refuses without changing either copy, since it was resolved
    some other way or ended by a change; compare the current file with the
    workspace's copies before discarding it. Copies differing in
    executability need --executable or --take. A conflict operation fails
    while another one on the same path is running on the same system. Writes
    of a copy wait for each other, since an apply that timed out may still be
    writing the remote copy, and apply fails without changing a copy that a
    later apply (through either endpoint) reached first; run --conflicts.
`},
}

// printHelp prints the usage summary, with the options other than conflict
// options and the list of help topics, or the help for the topic specified as
// an argument. The conflicts topic ends with the conflict options.
func printHelp(o *options, output io.Writer) error {
	if len(o.arguments) == 1 && o.arguments[0] == "sessions" {
		return fmt.Errorf("the sessions help topic is deprecated; use remote --help nodes")
	}
	if len(o.arguments) == 0 {
		fmt.Fprint(output, usage, flagUsages(o.flags, func(flag *pflag.Flag) bool {
			return o.conflictFlags.Lookup(flag.Name) == nil
		}))
		fmt.Fprintln(output, "\nHelp topics (remote --help <topic>):")
		for _, topic := range helpTopics {
			fmt.Fprintf(output, "  %-17s%s\n", topic.name, topic.summary)
		}
		return nil
	}
	names := make([]string, len(helpTopics))
	for t, topic := range helpTopics {
		if len(o.arguments) == 1 && o.arguments[0] == topic.name {
			fmt.Fprint(output, topic.text)
			if topic.name == "conflicts" {
				fmt.Fprint(output, o.conflictFlags.FlagUsagesWrapped(80))
			}
			return nil
		}
		names[t] = topic.name
	}
	return fmt.Errorf("unknown help topic %q (topics are %s)", strings.Join(o.arguments, " "), strings.Join(names, ", "))
}

// flagUsages formats the usage of the flags in the set that are selected by
// include, in the order in which they were defined.
func flagUsages(flags *pflag.FlagSet, include func(*pflag.Flag) bool) string {
	selected := pflag.NewFlagSet("", pflag.ContinueOnError)
	selected.SortFlags = false
	flags.VisitAll(func(flag *pflag.Flag) {
		if include(flag) {
			selected.AddFlag(flag)
		}
	})
	return selected.FlagUsagesWrapped(80)
}
