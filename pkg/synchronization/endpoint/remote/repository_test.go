package remote

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mutagen-io/mutagen/pkg/encoding"
	"github.com/mutagen-io/mutagen/pkg/synchronization"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
)

// testingPackReceiver is a synchronization.RepositoryReceiver that records what
// it receives.
type testingPackReceiver struct {
	// data is the data received.
	data []byte
	// sizes are the sizes of the parts received.
	sizes []int
	// finished indicates that the pack has been finished.
	finished bool
	// problem is the problem with which the pack was finished.
	problem string
}

// Receive implements synchronization.RepositoryReceiver.Receive.
func (r *testingPackReceiver) Receive(data []byte) error {
	if r.finished {
		return errors.New("pack already finished")
	}
	r.data = append(r.data, data...)
	r.sizes = append(r.sizes, len(data))
	return nil
}

// Finish implements synchronization.RepositoryReceiver.Finish.
func (r *testingPackReceiver) Finish(problem string) error {
	if r.finished {
		return errors.New("pack already finished")
	}
	r.finished, r.problem = true, problem
	return nil
}

// testingRepositoryEndpoint is a synchronization.Endpoint that only implements
// the repository methods.
type testingRepositoryEndpoint struct {
	synchronization.Endpoint
	// haves are the commits that StageRepository returns.
	haves [][]byte
	// receiver is the receiver that StageRepository returns, if any.
	receiver *testingPackReceiver
	// pack is the pack that SupplyRepository supplies.
	pack []byte
	// problem is the problem with which SupplyRepository fails to produce the
	// pack, if any.
	problem string
	// failure is the error with which SupplyRepository and
	// TransitionRepository fail, if any, without finishing the pack.
	failure string
	// missing are the commits that StageCommits returns as missing.
	missing [][]byte
	// commits and supplyHaves are the arguments of the last SupplyRepository.
	commits, supplyHaves [][]byte
	// stagedCommits are the commits that StageCommits has received.
	stagedCommits [][]byte
	// branchActions are the actions that TransitionBranches has received.
	branchActions []*core.RepositoryBranchAction
	// actions are the actions that StageRepository and TransitionRepository
	// have received.
	actions []*core.RepositoryAction
}

// StageRepository implements synchronization.Endpoint.StageRepository.
func (e *testingRepositoryEndpoint) StageRepository(_ context.Context, action *core.RepositoryAction) ([][]byte, synchronization.RepositoryReceiver, error) {
	e.actions = append(e.actions, action)
	if e.receiver == nil {
		return e.haves, nil, nil
	}
	return e.haves, e.receiver, nil
}

// SupplyRepository implements synchronization.Endpoint.SupplyRepository.
func (e *testingRepositoryEndpoint) SupplyRepository(_ context.Context, commits, haves [][]byte, receiver synchronization.RepositoryReceiver) (*core.Problem, error) {
	e.commits, e.supplyHaves = commits, haves
	if e.failure != "" {
		return nil, errors.New(e.failure)
	} else if e.problem != "" {
		return &core.Problem{Path: ".git", Error: e.problem}, receiver.Finish(e.problem)
	} else if err := receiver.Receive(e.pack); err != nil {
		return nil, err
	}
	return nil, receiver.Finish("")
}

// TransitionRepository implements
// synchronization.Endpoint.TransitionRepository.
func (e *testingRepositoryEndpoint) TransitionRepository(_ context.Context, action *core.RepositoryAction) (*core.RepositoryResult, error) {
	e.actions = append(e.actions, action)
	if e.failure != "" {
		return nil, errors.New(e.failure)
	}
	return &core.RepositoryResult{Outcome: core.RepositoryOutcome_Moved}, nil
}

// StageCommits implements synchronization.Endpoint.StageCommits.
func (e *testingRepositoryEndpoint) StageCommits(_ context.Context, commits [][]byte) ([][]byte, [][]byte, synchronization.RepositoryReceiver, error) {
	e.stagedCommits = commits
	if e.failure != "" {
		return nil, nil, nil, errors.New(e.failure)
	} else if e.receiver == nil {
		return e.missing, nil, nil, nil
	}
	return e.missing, e.haves, e.receiver, nil
}

// TransitionBranches implements synchronization.Endpoint.TransitionBranches.
func (e *testingRepositoryEndpoint) TransitionBranches(_ context.Context, actions []*core.RepositoryBranchAction) ([]*core.RepositoryResult, error) {
	e.branchActions = actions
	if e.failure != "" {
		return nil, errors.New(e.failure)
	}
	results := make([]*core.RepositoryResult, len(actions))
	for a := range actions {
		results[a] = &core.RepositoryResult{Outcome: core.RepositoryOutcome_Moved}
	}
	return results, nil
}

// newTestingRepositoryClient connects a client to a server for the specified
// endpoint over an in-memory connection. It returns the client and a channel
// that receives the server's error once it terminates.
func newTestingRepositoryClient(t *testing.T, endpoint synchronization.Endpoint) (*endpointClient, <-chan error) {
	clientConnection, serverConnection := net.Pipe()
	clientOutbound, serverOutbound := bufio.NewWriter(clientConnection), bufio.NewWriter(serverConnection)
	client := &endpointClient{
		closer:  clientConnection,
		flusher: clientOutbound,
		encoder: encoding.NewProtobufEncoder(clientOutbound),
		decoder: encoding.NewProtobufDecoder(bufio.NewReader(clientConnection)),
	}
	server := &endpointServer{
		endpoint: endpoint,
		flusher:  serverOutbound,
		encoder:  encoding.NewProtobufEncoder(serverOutbound),
		decoder:  encoding.NewProtobufDecoder(bufio.NewReader(serverConnection)),
	}
	done := make(chan error, 1)
	go func() {
		done <- server.serve()
		serverConnection.Close()
	}()
	t.Cleanup(func() {
		clientConnection.Close()
	})
	return client, done
}

// testingPack creates pack data of the specified size, with content that
// varies, so that misplaced chunks are detected.
func testingPack(size int) []byte {
	pack := make([]byte, size)
	for i := range pack {
		pack[i] = byte(i % 251)
	}
	return pack
}

// testingAction is a valid repository action.
var testingAction = &core.RepositoryAction{
	Old:    &core.Repository{Commit: bytes.Repeat([]byte{1}, 20), Branch: "main"},
	Target: &core.Repository{Commit: bytes.Repeat([]byte{2}, 20), Branch: "main"},
	Policy: core.RepositoryPolicy_FastForward,
}

// TestRepositoryStaging tests that a pack sent to a remote endpoint's receiver
// arrives intact, in chunks of bounded size, before the following request.
func TestRepositoryStaging(t *testing.T) {
	ctx := context.Background()
	endpoint := &testingRepositoryEndpoint{haves: [][]byte{testingAction.Old.Commit}, receiver: &testingPackReceiver{}}
	client, _ := newTestingRepositoryClient(t, endpoint)

	// Stage and send a pack of several megabytes in parts of various sizes.
	haves, receiver, err := client.StageRepository(ctx, testingAction)
	if err != nil {
		t.Fatal("unable to stage:", err)
	} else if receiver == nil {
		t.Fatal("no receiver")
	} else if !slices.EqualFunc(haves, endpoint.haves, bytes.Equal) {
		t.Error("incorrect commits:", haves)
	}
	pack := testingPack(3*1024*1024 + 17)
	for _, part := range [][]byte{pack[:5], pack[5 : 1024*1024], pack[1024*1024:]} {
		if err := receiver.Receive(part); err != nil {
			t.Fatal("unable to send pack:", err)
		}
	}
	if err := receiver.Finish(""); err != nil {
		t.Fatal("unable to finish pack:", err)
	}

	// Apply the action, which the server serves once it's received the pack.
	if result, err := client.TransitionRepository(ctx, testingAction); err != nil {
		t.Fatal("unable to apply action:", err)
	} else if result.Outcome != core.RepositoryOutcome_Moved {
		t.Error("incorrect result:", result)
	}
	if !bytes.Equal(endpoint.receiver.data, pack) || !endpoint.receiver.finished || endpoint.receiver.problem != "" {
		t.Error("pack not received intact")
	} else if slices.Max(endpoint.receiver.sizes) > maximumRepositoryChunkSize {
		t.Error("chunk too large:", slices.Max(endpoint.receiver.sizes))
	}
	if len(endpoint.actions) != 2 || !proto.Equal(endpoint.actions[0], testingAction) || !proto.Equal(endpoint.actions[1], testingAction) {
		t.Error("incorrect actions:", endpoint.actions)
	}

	// An endpoint that has the objects doesn't need a pack.
	endpoint.receiver = nil
	if haves, receiver, err := client.StageRepository(ctx, testingAction); err != nil {
		t.Fatal("unable to stage:", err)
	} else if receiver != nil || len(haves) != 1 {
		t.Error("unexpected staging results:", haves, receiver)
	}
}

// TestRepositorySupply tests that a pack supplied by a remote endpoint arrives
// intact, that a problem producing it is reported without terminating the
// connection, and that other failures are errors.
func TestRepositorySupply(t *testing.T) {
	ctx := context.Background()
	endpoint := &testingRepositoryEndpoint{pack: testingPack(2*1024*1024 + 3)}
	client, done := newTestingRepositoryClient(t, endpoint)
	commits := [][]byte{testingAction.Target.Commit, bytes.Repeat([]byte{3}, 20)}
	haves := [][]byte{testingAction.Old.Commit}

	// Supply a pack.
	receiver := &testingPackReceiver{}
	if problem, err := client.SupplyRepository(ctx, commits, haves, receiver); err != nil {
		t.Fatal("unable to supply:", err)
	} else if problem != nil {
		t.Error("unexpected problem:", problem)
	}
	if !bytes.Equal(receiver.data, endpoint.pack) || !receiver.finished || receiver.problem != "" {
		t.Error("pack not received intact")
	} else if slices.Max(receiver.sizes) > maximumRepositoryChunkSize {
		t.Error("chunk too large:", slices.Max(receiver.sizes))
	}
	if !slices.EqualFunc(endpoint.commits, commits, bytes.Equal) || !slices.EqualFunc(endpoint.supplyHaves, haves, bytes.Equal) {
		t.Error("incorrect supply arguments")
	}

	// A problem producing the pack is reported, and the connection remains
	// usable.
	endpoint.problem = "the repository is shallow"
	receiver = &testingPackReceiver{}
	if problem, err := client.SupplyRepository(ctx, commits, haves, receiver); err != nil {
		t.Fatal("unable to supply:", err)
	} else if problem == nil || problem.Path != ".git" || problem.Error != endpoint.problem {
		t.Error("incorrect problem:", problem)
	}
	if len(receiver.data) != 0 || !receiver.finished || receiver.problem != endpoint.problem {
		t.Error("pack not finished with problem")
	}
	if _, err := client.TransitionRepository(ctx, testingAction); err != nil {
		t.Fatal("connection unusable after problem:", err)
	}

	// An error applying an action is reported without terminating the
	// connection.
	endpoint.failure = "unable to run Git"
	if _, err := client.TransitionRepository(ctx, testingAction); err == nil || !strings.Contains(err.Error(), endpoint.failure) {
		t.Error("incorrect transition error:", err)
	}

	// An error supplying the pack finishes the receiver, is reported, and
	// terminates the server.
	receiver = &testingPackReceiver{}
	if _, err := client.SupplyRepository(ctx, commits, haves, receiver); err == nil || !strings.Contains(err.Error(), endpoint.failure) {
		t.Error("incorrect supply error:", err)
	}
	if !receiver.finished || receiver.problem == "" {
		t.Error("pack not finished after error")
	}
	if err := <-done; err == nil {
		t.Error("server not terminated")
	}
}

// testingBranchActions are valid branch actions.
var testingBranchActions = []*core.RepositoryBranchAction{
	{Name: "created", Target: bytes.Repeat([]byte{2}, 20)},
	{Name: "deleted", Old: bytes.Repeat([]byte{1}, 20)},
}

// TestBranchTransition tests the staging of commits on a remote endpoint and
// the application of branch actions that need them.
func TestBranchTransition(t *testing.T) {
	ctx := context.Background()
	commits := [][]byte{bytes.Repeat([]byte{2}, 20), bytes.Repeat([]byte{3}, 20)}
	endpoint := &testingRepositoryEndpoint{
		missing: commits[:1], haves: [][]byte{bytes.Repeat([]byte{1}, 20)}, receiver: &testingPackReceiver{},
	}
	client, _ := newTestingRepositoryClient(t, endpoint)

	// Stage commits, one of which is missing, and send the pack.
	missing, haves, receiver, err := client.StageCommits(ctx, commits)
	if err != nil {
		t.Fatal("unable to stage:", err)
	} else if receiver == nil {
		t.Fatal("no receiver")
	} else if !slices.EqualFunc(missing, endpoint.missing, bytes.Equal) || !slices.EqualFunc(haves, endpoint.haves, bytes.Equal) {
		t.Error("incorrect commits:", missing, haves)
	} else if !slices.EqualFunc(endpoint.stagedCommits, commits, bytes.Equal) {
		t.Error("incorrect requested commits:", endpoint.stagedCommits)
	}
	pack := testingPack(300 * 1024)
	if err := receiver.Receive(pack); err != nil {
		t.Fatal("unable to send pack:", err)
	} else if err := receiver.Finish(""); err != nil {
		t.Fatal("unable to finish pack:", err)
	}

	// Apply the actions, which the server serves once it's received the pack.
	results, err := client.TransitionBranches(ctx, testingBranchActions)
	if err != nil {
		t.Fatal("unable to apply actions:", err)
	} else if len(results) != 2 || results[0].Outcome != core.RepositoryOutcome_Moved {
		t.Error("incorrect results:", results)
	}
	if !bytes.Equal(endpoint.receiver.data, pack) || !endpoint.receiver.finished {
		t.Error("pack not received intact")
	}
	if !slices.EqualFunc(endpoint.branchActions, testingBranchActions, func(a, b *core.RepositoryBranchAction) bool { return proto.Equal(a, b) }) {
		t.Error("incorrect actions:", endpoint.branchActions)
	}

	// Missing commits don't imply that a pack is expected.
	endpoint.receiver = nil
	if missing, _, receiver, err := client.StageCommits(ctx, commits); err != nil {
		t.Fatal("unable to stage:", err)
	} else if receiver != nil || len(missing) != 1 {
		t.Error("unexpected staging results:", missing, receiver)
	}

	// Errors are reported.
	endpoint.failure = "unable to run Git"
	if _, err := client.TransitionBranches(ctx, testingBranchActions); err == nil || !strings.Contains(err.Error(), endpoint.failure) {
		t.Error("incorrect transition error:", err)
	}
	if _, _, _, err := client.StageCommits(ctx, commits); err == nil || !strings.Contains(err.Error(), endpoint.failure) {
		t.Error("incorrect staging error:", err)
	}
}

// TestBranchResponseValidation tests that a response to a branch transition
// request needs a valid result for each action, unless there's an error.
func TestBranchResponseValidation(t *testing.T) {
	moved := &core.RepositoryResult{Outcome: core.RepositoryOutcome_Moved}
	for _, test := range []struct {
		response *TransitionBranchesResponse
		valid    bool
	}{
		{&TransitionBranchesResponse{Results: []*core.RepositoryResult{moved, moved}}, true},
		{&TransitionBranchesResponse{Error: "error"}, true},
		{&TransitionBranchesResponse{Results: []*core.RepositoryResult{moved}}, false},
		{&TransitionBranchesResponse{Results: []*core.RepositoryResult{moved, {}}}, false},
		{&TransitionBranchesResponse{Error: "error", Results: []*core.RepositoryResult{moved, moved}}, false},
		{nil, false},
	} {
		if err := test.response.ensureValid(2); (err == nil) != test.valid {
			t.Errorf("incorrect validity of %v: %v", test.response, err)
		}
	}
}

// TestRepositoryMessageValidation tests the validation of the messages that
// transmit repository operations.
func TestRepositoryMessageValidation(t *testing.T) {
	commit := bytes.Repeat([]byte{1}, 20)
	tests := []struct {
		description string
		message     interface{ ensureValid() error }
		valid       bool
	}{
		{"staging request", &StageRepositoryRequest{Action: testingAction}, true},
		{"staging request without action", &StageRepositoryRequest{}, false},
		{"conditional attachment", &StageRepositoryRequest{Action: &core.RepositoryAction{
			Target: testingAction.Target, Policy: core.RepositoryPolicy_FastForward,
		}}, false},
		{"staging response", &StageRepositoryResponse{Haves: [][]byte{commit}, Receive: true}, true},
		{"staging response with invalid commit", &StageRepositoryResponse{Haves: [][]byte{{1}}}, false},
		{"staging response with error and pack", &StageRepositoryResponse{Error: "error", Receive: true}, false},
		{"supply request", &SupplyRepositoryRequest{Commits: [][]byte{commit}, Haves: [][]byte{commit}}, true},
		{"supply request without commit", &SupplyRepositoryRequest{}, false},
		{"supply request with invalid commit", &SupplyRepositoryRequest{Commits: [][]byte{commit, {1}}}, false},
		{"supply request with invalid have", &SupplyRepositoryRequest{Commits: [][]byte{commit}, Haves: [][]byte{{1}}}, false},
		{"chunk", &RepositoryChunk{Data: make([]byte, maximumRepositoryChunkSize)}, true},
		{"oversized chunk", &RepositoryChunk{Data: make([]byte, maximumRepositoryChunkSize+1)}, false},
		{"end of pack", &RepositoryChunk{Done: true}, true},
		{"end of pack with problem", &RepositoryChunk{Done: true, Problem: "problem"}, true},
		{"end of pack with data", &RepositoryChunk{Done: true, Data: commit}, false},
		{"problem before end of pack", &RepositoryChunk{Problem: "problem"}, false},
		{"supply response", &SupplyRepositoryResponse{}, true},
		{"supply response with problem", &SupplyRepositoryResponse{Problem: &core.Problem{Path: ".git", Error: "problem"}}, true},
		{"supply response with invalid problem", &SupplyRepositoryResponse{Problem: &core.Problem{Path: ".git"}}, false},
		{"transition request", &TransitionRepositoryRequest{Action: testingAction}, true},
		{"transition request without action", &TransitionRepositoryRequest{}, false},
		{"transition response", &TransitionRepositoryResponse{Result: &core.RepositoryResult{Outcome: core.RepositoryOutcome_Ahead}}, true},
		{"transition response without result", &TransitionRepositoryResponse{}, false},
		{"transition response with error", &TransitionRepositoryResponse{Error: "error"}, true},
		{"transition response with error and result", &TransitionRepositoryResponse{
			Error: "error", Result: &core.RepositoryResult{Outcome: core.RepositoryOutcome_Moved},
		}, false},
		{"transition response with failure without problem", &TransitionRepositoryResponse{Result: &core.RepositoryResult{}}, false},
		{"commit staging request", &StageCommitsRequest{Commits: [][]byte{commit}}, true},
		{"commit staging request with invalid commit", &StageCommitsRequest{Commits: [][]byte{{1}}}, false},
		{"commit staging response", &StageCommitsResponse{Missing: [][]byte{commit}, Haves: [][]byte{commit}, Receive: true}, true},
		{"commit staging response with invalid commit", &StageCommitsResponse{Missing: [][]byte{{1}}}, false},
		{"commit staging response with pack but no missing commits", &StageCommitsResponse{Receive: true}, false},
		{"commit staging response with error and commits", &StageCommitsResponse{Error: "error", Missing: [][]byte{commit}}, false},
		{"branch transition request", &TransitionBranchesRequest{Actions: testingBranchActions}, true},
		{"branch transition request with invalid action", &TransitionBranchesRequest{Actions: []*core.RepositoryBranchAction{{Name: "a"}}}, false},
		{"endpoint request for branches", &EndpointRequest{TransitionBranches: &TransitionBranchesRequest{}}, true},
		{"endpoint request", &EndpointRequest{StageRepository: &StageRepositoryRequest{}}, true},
		{"endpoint request with two requests", &EndpointRequest{
			SupplyRepository:     &SupplyRepositoryRequest{},
			TransitionRepository: &TransitionRepositoryRequest{},
		}, false},
	}
	for _, test := range tests {
		if err := test.message.ensureValid(); (err == nil) != test.valid {
			t.Errorf("%s: incorrect validity: %v", test.description, err)
		}
	}
}
