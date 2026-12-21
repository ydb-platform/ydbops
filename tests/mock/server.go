package mock

import (
	"context"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/ydb-platform/ydb-go-genproto/Ydb_Auth_V1"
	"github.com/ydb-platform/ydb-go-genproto/Ydb_Cms_V1"
	"github.com/ydb-platform/ydb-go-genproto/Ydb_Discovery_V1"
	"github.com/ydb-platform/ydb-go-genproto/draft/Ydb_Maintenance_V1"

	//nolint:staticcheck
	. "github.com/ydb-platform/ydb-go-genproto/draft/protos/Ydb_Maintenance"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Auth"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Cms"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Discovery"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Operations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ydb-platform/ydbops/internal/collections"
)

var (
	TestUser             = "test-user"
	TestPassword         = "test-password"
	TokenForTestUsername = "test-token-here-you-go"
)

type fakeMaintenanceTask struct {
	options           *MaintenanceTaskOptions
	actionGroups      []*ActionGroup
	actionGroupStates []*ActionGroupStates
}

type AdditionalTestBehaviour struct {
	RestartNodesOnNewVersion      string
	SignalDelayMs                 int // Send SIGTERM after this delay in milliseconds
	MaxDynnodesPerformedPerTenant int
	MaximumExpectedDuration       time.Duration
	InjectNonLockAction           bool
}

type YdbMock struct {
	Ydb_Maintenance_V1.UnimplementedMaintenanceServiceServer
	Ydb_Cms_V1.UnimplementedCmsServiceServer
	Ydb_Auth_V1.UnimplementedAuthServiceServer
	Ydb_Discovery_V1.UnimplementedDiscoveryServiceServer

	grpcServer              *grpc.Server
	caFile                  string
	keyFile                 string
	additionalTestBehaviour AdditionalTestBehaviour
	requiredDatabase        string

	// This field contains the list of Nodes that is suitable to return
	// to ListClusterNodes request from rolling restart.
	nodes []*Node
	// This is a layout of the cluster - for example, if the cluster has
	// block-4-2 erasure type and contains 8 storage nodes, then it has
	// only one group: {1, 2, 3, 4, 5, 6, 7, 8}.
	nodeGroups [][]uint32

	// This is just a log of all requests that rolling-restart has sent to
	// the CMS. It is populated during the test and then used only once to
	// check against the expected messages.
	RequestLog []proto.Message

	// All the following fields change during CMS lifetime:

	tasks map[string]*fakeMaintenanceTask
	// These two fields are just 'indexes', they can be calculated from `tasks`
	// but are used for convenience in CMS logic.
	isNodeCurrentlyReleased map[uint32]bool
	actionToActionUID       map[*Action]*ActionUid
}

func makeSuccessfulOperation() *Ydb_Operations.Operation {
	return &Ydb_Operations.Operation{
		Ready:  true,
		Status: Ydb.StatusIds_SUCCESS,
	}
}

func makeFaultyOperation() *Ydb_Operations.Operation {
	return &Ydb_Operations.Operation{
		Ready:  true,
		Status: Ydb.StatusIds_BAD_REQUEST,
	}
}

func wrapIntoOperation(result proto.Message) *Ydb_Operations.Operation {
	op := makeSuccessfulOperation()
	marshalledResult, _ := anypb.New(result)
	op.Result = marshalledResult
	return op
}

func (s *YdbMock) ListClusterNodes(ctx context.Context, req *ListClusterNodesRequest) (*ListClusterNodesResponse, error) {
	s.RequestLog = append(s.RequestLog, req)
	result := &ListClusterNodesResult{
		Nodes: s.nodes,
	}
	return &ListClusterNodesResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) CreateMaintenanceTask(ctx context.Context, req *CreateMaintenanceTaskRequest) (*MaintenanceTaskResponse, error) {
	s.RequestLog = append(s.RequestLog, proto.Clone(req))

	taskUid := req.TaskOptions.TaskUid
	s.tasks[taskUid] = &fakeMaintenanceTask{
		options:           req.TaskOptions,
		actionGroups:      req.ActionGroups,
		actionGroupStates: s.makeGroupStatesFor(req.TaskOptions, req.ActionGroups),
	}

	result := &MaintenanceTaskResult{
		TaskUid:           taskUid,
		ActionGroupStates: s.tasks[taskUid].actionGroupStates,
	}

	if s.additionalTestBehaviour.InjectNonLockAction {
		injected := &ActionGroupStates{
			ActionStates: []*ActionState{
				{
					Action:   &Action{},
					Status:   ActionState_ACTION_STATUS_PERFORMED,
					Deadline: timestamppb.New(time.Now().Add(time.Minute * 3)),
					ActionUid: &ActionUid{
						TaskUid:  taskUid,
						GroupId:  "injected-group",
						ActionId: "injected-action",
					},
				},
			},
		}
		result.ActionGroupStates = append([]*ActionGroupStates{injected}, result.ActionGroupStates...)
	}

	return &MaintenanceTaskResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) DropMaintenanceTask(ctx context.Context, req *DropMaintenanceTaskRequest) (*ManageMaintenanceTaskResponse, error) {
	s.RequestLog = append(s.RequestLog, req)
	// When we drop a task, some other tasks's actions can be turned into PERFORMED.
	// We don't recalculate all actions states right now, we'll do it on demand, when the
	// client comes for the particular task. For now, we only actualize our helper indexes:
	for _, ag := range s.tasks[req.TaskUid].actionGroups {
		for _, action := range ag.Actions {
			delete(s.actionToActionUID, action)
			if lock := action.GetLockAction(); lock != nil {
				s.isNodeCurrentlyReleased[lock.Scope.GetNodeId()] = false
			}
		}
	}
	delete(s.tasks, req.TaskUid)

	return &ManageMaintenanceTaskResponse{Operation: makeSuccessfulOperation()}, nil
}

func (s *YdbMock) ListMaintenanceTasks(ctx context.Context, req *ListMaintenanceTasksRequest) (*ListMaintenanceTasksResponse, error) {
	s.RequestLog = append(s.RequestLog, req)
	taskUids := make([]string, 0, len(s.tasks))
	// Note that we don't calculate anything in this request. ListMaintenanceTasks is very simple -
	// it returns the existing task uids, nothing more. Actual content of each task is not returned.
	for task := range s.tasks {
		taskUids = append(taskUids, task)
	}
	result := &ListMaintenanceTasksResult{
		TasksUids: taskUids,
	}
	return &ListMaintenanceTasksResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) GetMaintenanceTask(
	ctx context.Context,
	req *GetMaintenanceTaskRequest,
) (*GetMaintenanceTaskResponse, error) {
	s.RequestLog = append(s.RequestLog, req)

	result := &GetMaintenanceTaskResult{
		TaskOptions:       s.tasks[req.TaskUid].options,
		ActionGroupStates: s.tasks[req.TaskUid].actionGroupStates,
	}

	return &GetMaintenanceTaskResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) CompleteAction(ctx context.Context, req *CompleteActionRequest) (*ManageActionResponse, error) {
	s.RequestLog = append(s.RequestLog, req)

	actionStatuses := make([]*ManageActionResult_Status, 0, len(req.ActionUids))

	for _, completedActionUid := range req.ActionUids {
		task := s.tasks[completedActionUid.TaskUid]

		if s.additionalTestBehaviour.RestartNodesOnNewVersion != "" {
			for _, actionGroup := range task.actionGroups {
				lock := actionGroup.Actions[0].GetLockAction()
				nodeHost := lock.Scope.GetHost()
				nodeId := lock.Scope.GetNodeId()

				for _, node := range s.nodes {
					if node.NodeId == nodeId || node.Host == nodeHost {
						node.Version = s.additionalTestBehaviour.RestartNodesOnNewVersion
					}
				}
			}
		}

		s.cleanupActionByID(completedActionUid.ActionId)

		actionStatuses = append(actionStatuses, &ManageActionResult_Status{
			ActionUid: completedActionUid,
			Status:    Ydb.StatusIds_SUCCESS,
		})
	}

	result := &ManageActionResult{
		ActionStatuses: actionStatuses,
	}
	return &ManageActionResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) RefreshMaintenanceTask(ctx context.Context, req *RefreshMaintenanceTaskRequest) (*MaintenanceTaskResponse, error) {
	s.RequestLog = append(s.RequestLog, req)
	s.refreshStatesForTask(req.TaskUid)
	result := &MaintenanceTaskResult{
		TaskUid:           req.TaskUid,
		ActionGroupStates: s.tasks[req.TaskUid].actionGroupStates,
		RetryAfter:        timestamppb.New(time.Now().Add(time.Minute * 3)),
	}

	return &MaintenanceTaskResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) WhoAmI(ctx context.Context, req *Ydb_Discovery.WhoAmIRequest) (*Ydb_Discovery.WhoAmIResponse, error) {
	s.RequestLog = append(s.RequestLog, req)
	// TODO check that the grpc authentication header contains the token equal to TokenForTestUsername
	// maybe adding this as the third arg to this function will help: opts ...grpc.CallOption
	result := &Ydb_Discovery.WhoAmIResult{
		User:   TestUser,
		Groups: []string{},
	}
	return &Ydb_Discovery.WhoAmIResponse{Operation: wrapIntoOperation(result)}, nil
}

func (s *YdbMock) Login(ctx context.Context, req *Ydb_Auth.LoginRequest) (*Ydb_Auth.LoginResponse, error) {
	s.RequestLog = append(s.RequestLog, req)
	if req.Password == TestPassword && req.User == TestUser {
		result := &Ydb_Auth.LoginResult{
			Token: TokenForTestUsername,
		}
		return &Ydb_Auth.LoginResponse{Operation: wrapIntoOperation(result)}, nil
	}

	return &Ydb_Auth.LoginResponse{Operation: makeFaultyOperation()}, fmt.Errorf("incorrect credentials")
}

func (s *YdbMock) ListDatabases(ctx context.Context, req *Ydb_Cms.ListDatabasesRequest) (*Ydb_Cms.ListDatabasesResponse, error) {
	s.RequestLog = append(s.RequestLog, req)

	paths := make(map[string]bool)
	for _, node := range s.nodes {
		if node.GetDynamic() != nil {
			paths[node.GetDynamic().GetTenant()] = true
		}
	}

	result := &Ydb_Cms.ListDatabasesResult{
		Paths: collections.Keys(paths),
	}

	return &Ydb_Cms.ListDatabasesResponse{Operation: wrapIntoOperation(result)}, nil
}

func NewYdbMockServer() *YdbMock {
	server := &YdbMock{
		tasks:                   make(map[string]*fakeMaintenanceTask),
		actionToActionUID:       make(map[*Action]*ActionUid),
		nodes:                   nil, // cluster node configuration filled by the test itself
		nodeGroups:              nil, // cluster node configuration filled by the test itself
		isNodeCurrentlyReleased: nil, // cluster node configuration filled by the test itself
	}

	return server
}

func (s *YdbMock) SetupSimpleTLS(caFile, keyFile string) {
	s.caFile = caFile
	s.keyFile = keyFile
}

func (s *YdbMock) StartOn(port int) {
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}

	serverOptions := []grpc.ServerOption{grpc.UnaryInterceptor(s.requireDatabase)}
	if s.caFile != "" && s.keyFile != "" {
		creds, err := credentials.NewServerTLSFromFile(s.caFile, s.keyFile)
		if err != nil {
			log.Fatal(err)
		}
		serverOptions = append(serverOptions, grpc.Creds(creds))
	}
	s.grpcServer = grpc.NewServer(serverOptions...)

	Ydb_Maintenance_V1.RegisterMaintenanceServiceServer(s.grpcServer, s)
	Ydb_Auth_V1.RegisterAuthServiceServer(s.grpcServer, s)
	Ydb_Discovery_V1.RegisterDiscoveryServiceServer(s.grpcServer, s)
	Ydb_Cms_V1.RegisterCmsServiceServer(s.grpcServer, s)

	go func() {
		_ = s.grpcServer.Serve(lis)
	}()
}

func (s *YdbMock) requireDatabase(
	ctx context.Context,
	req any,
	_ *grpc.UnaryServerInfo,
	handler grpc.UnaryHandler,
) (any, error) {
	if s.requiredDatabase != "" {
		values := metadata.ValueFromIncomingContext(ctx, "x-ydb-database")
		if len(values) != 1 || values[0] != s.requiredDatabase {
			return nil, status.Errorf(codes.InvalidArgument, "database metadata = %v, want [%s]", values, s.requiredDatabase)
		}
	}
	return handler(ctx, req)
}

func (s *YdbMock) Teardown() {
	s.grpcServer.GracefulStop()
}

func (s *YdbMock) SetMockBehaviour(additionalMockBehaviour AdditionalTestBehaviour) {
	s.additionalTestBehaviour = additionalMockBehaviour
}

func (s *YdbMock) SetRequiredDatabase(database string) {
	s.requiredDatabase = database
}
