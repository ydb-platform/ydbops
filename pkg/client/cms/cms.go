package cms

import (
	"context"
	"fmt"

	"github.com/ydb-platform/ydb-go-genproto/Ydb_Cms_V1"
	"github.com/ydb-platform/ydb-go-genproto/draft/Ydb_Maintenance_V1"
	"github.com/ydb-platform/ydb-go-genproto/draft/protos/Ydb_Maintenance"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Cms"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Operations"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ydb-platform/ydbops/internal/collections"
	"github.com/ydb-platform/ydbops/pkg/client"
	authprovider "github.com/ydb-platform/ydbops/pkg/client/auth/provider"
	"github.com/ydb-platform/ydbops/pkg/client/connectionsfactory"
	"github.com/ydb-platform/ydbops/pkg/utils"
)

const (
	defaultRetryCount = 5
)

type OperationError struct {
	Operation *Ydb_Operations.Operation
}

func (e *OperationError) Error() string {
	return fmt.Sprintf("CMS operation failed with status %s", e.Operation.GetStatus())
}

func operationErrorFromOperation(op *Ydb_Operations.Operation) error {
	return &OperationError{Operation: op}
}

type CMS interface {
	Tenants() ([]string, error)
	Nodes() ([]*Ydb_Maintenance.Node, error)
}

type Client interface {
	CMS
	Maintenance

	SetContext(ctx context.Context)
	WithContext(ctx context.Context) Client
	Close() error
}

type defaultCMSClient struct {
	ctx                 context.Context
	logger              *zap.SugaredLogger
	connectionsFactory  connectionsfactory.Factory
	credentialsProvider authprovider.Provider
}

func NewCMSClient(
	connectionsFactory connectionsfactory.Factory,
	logger *zap.SugaredLogger,
	cp authprovider.Provider,
) Client {
	return &defaultCMSClient{
		ctx:                 context.Background(),
		logger:              logger,
		connectionsFactory:  connectionsFactory,
		credentialsProvider: cp,
	}
}

// WithContext returns a copy so concurrent node drains have independent deadlines.
func (c *defaultCMSClient) WithContext(ctx context.Context) Client {
	clone := *c
	clone.ctx = ctx
	return &clone
}

func (c *defaultCMSClient) SetContext(ctx context.Context) {
	c.ctx = ctx
}

func (c *defaultCMSClient) Tenants() ([]string, error) {
	result := Ydb_Cms.ListDatabasesResult{}
	c.logger.Debug("Invoke ListDatabases method")
	_, err := c.executeCMSOperation(&result, func(ctx context.Context, cl Ydb_Cms_V1.CmsServiceClient) (client.OperationResponse, error) {
		return cl.ListDatabases(ctx, &Ydb_Cms.ListDatabasesRequest{OperationParams: c.connectionsFactory.OperationParams()})
	})
	if err != nil {
		return nil, err
	}

	s := collections.SortBy(result.Paths,
		func(l string, r string) bool {
			return l < r
		},
	)
	return s, nil
}

func (c *defaultCMSClient) Nodes() ([]*Ydb_Maintenance.Node, error) {
	result := Ydb_Maintenance.ListClusterNodesResult{}
	c.logger.Debug("Invoke ListClusterNodes method")
	_, err := c.executeMaintenanceOperation(&result,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			return cl.ListClusterNodes(ctx, &Ydb_Maintenance.ListClusterNodesRequest{
				OperationParams: c.connectionsFactory.OperationParams(),
			})
		},
	)
	if err != nil {
		return nil, err
	}

	nodes := collections.SortBy(result.Nodes,
		func(l *Ydb_Maintenance.Node, r *Ydb_Maintenance.Node) bool {
			return l.NodeId < r.NodeId
		},
	)

	return nodes, nil
}

func (c *defaultCMSClient) ListMaintenanceTaskUIDs(userSID *string) ([]string, error) {
	result := Ydb_Maintenance.ListMaintenanceTasksResult{}
	c.logger.Debug("Invoke ListMaintenanceTasks method")
	request := &Ydb_Maintenance.ListMaintenanceTasksRequest{
		OperationParams: c.connectionsFactory.OperationParams(),
	}
	if userSID != nil {
		request.User = userSID
	}
	_, err := c.executeMaintenanceOperation(&result,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			return cl.ListMaintenanceTasks(ctx, request)
		},
	)
	if err != nil {
		return nil, err
	}

	return result.TasksUids, nil
}

func (c *defaultCMSClient) MaintenanceTasks(userSID string) ([]MaintenanceTask, error) {
	taskUIDs, err := c.ListMaintenanceTaskUIDs(&userSID)
	if err != nil {
		return nil, err
	}

	return c.queryEachTaskForActions(taskUIDs)
}

func (c *defaultCMSClient) GetMaintenanceTask(taskID string) (MaintenanceTask, error) {
	result := Ydb_Maintenance.GetMaintenanceTaskResult{}
	var lastResponse *Ydb_Maintenance.GetMaintenanceTaskResponse
	c.logger.Debugf("Invoke GetMaintenanceTask method for task %s", taskID)
	_, err := c.executeMaintenanceOperation(&result,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			response, err := cl.GetMaintenanceTask(ctx, &Ydb_Maintenance.GetMaintenanceTaskRequest{
				TaskUid: taskID,
			})
			if response != nil {
				lastResponse = response
			}
			return response, err
		},
	)
	if err != nil {
		if lastResponse != nil {
			return nil, fmt.Errorf("GetMaintenanceTask for task %s failed: %w; last received response: %s", taskID, err, lastResponse)
		}
		return nil, fmt.Errorf("GetMaintenanceTask for task %s failed: %w; no response received", taskID, err)
	}

	return &maintenanceTaskResult{
		TaskUID:           taskID,
		ActionGroupStates: result.ActionGroupStates,
	}, nil
}

func wrapSingleScopeInActionGroup(
	scope *Ydb_Maintenance.ActionScope,
	taskType MaintenanceTaskType,
	duration *durationpb.Duration,
) (*Ydb_Maintenance.ActionGroup, error) {
	var action *Ydb_Maintenance.Action
	switch taskType {
	case LockTask:
		action = &Ydb_Maintenance.Action{
			Action: &Ydb_Maintenance.Action_LockAction{
				LockAction: &Ydb_Maintenance.LockAction{
					Scope:    scope,
					Duration: duration,
				},
			},
		}
	case DrainTask:
		action = &Ydb_Maintenance.Action{
			Action: &Ydb_Maintenance.Action_DrainAction{
				DrainAction: &Ydb_Maintenance.DrainAction{
					Scope: scope,
				},
			},
		}
	default:
		return nil, invalidMaintenanceTaskType(taskType)
	}

	return &Ydb_Maintenance.ActionGroup{
		Actions: []*Ydb_Maintenance.Action{action},
	}, nil
}

func actionGroupsFromNodes(params MaintenanceTaskParams) ([]*Ydb_Maintenance.ActionGroup, error) {
	ags := make([]*Ydb_Maintenance.ActionGroup, 0, len(params.Nodes))

	for _, node := range params.Nodes {
		scope := &Ydb_Maintenance.ActionScope{
			Scope: &Ydb_Maintenance.ActionScope_NodeId{
				NodeId: node.NodeId,
			},
		}

		group, err := wrapSingleScopeInActionGroup(scope, params.TaskType, params.Duration)
		if err != nil {
			return nil, err
		}
		ags = append(ags, group)
	}

	return ags, nil
}

func actionGroupsFromHosts(params MaintenanceTaskParams) ([]*Ydb_Maintenance.ActionGroup, error) {
	ags := make([]*Ydb_Maintenance.ActionGroup, 0, len(params.Hosts))

	for _, hostFQDN := range params.Hosts {
		scope := &Ydb_Maintenance.ActionScope{
			Scope: &Ydb_Maintenance.ActionScope_Host{
				Host: hostFQDN,
			},
		}

		group, err := wrapSingleScopeInActionGroup(scope, params.TaskType, params.Duration)
		if err != nil {
			return nil, err
		}
		ags = append(ags, group)
	}

	return ags, nil
}

func invalidMaintenanceTaskType(taskType MaintenanceTaskType) error {
	return fmt.Errorf("specified invalid maintenance task type: %d. Available choices: lock, drain", taskType)
}

func validateMaintenanceTaskType(taskType MaintenanceTaskType) error {
	switch taskType {
	case LockTask, DrainTask:
		return nil
	default:
		return invalidMaintenanceTaskType(taskType)
	}
}

func (c *defaultCMSClient) CreateMaintenanceTask(params MaintenanceTaskParams) (MaintenanceTask, error) {
	if err := validateMaintenanceTaskType(params.TaskType); err != nil {
		return nil, err
	}

	request := &Ydb_Maintenance.CreateMaintenanceTaskRequest{
		TaskOptions: &Ydb_Maintenance.MaintenanceTaskOptions{
			TaskUid:          params.TaskUID,
			AvailabilityMode: params.AvailabilityMode,
			Priority:         params.Priority,
			Description:      "Rolling restart maintenance task",
		},
	}
	if params.TaskType != DrainTask {
		request.OperationParams = c.connectionsFactory.OperationParams()
	}

	var err error
	if params.ScopeType == NodeScope {
		request.ActionGroups, err = actionGroupsFromNodes(params)
	} else { // HostScope
		request.ActionGroups, err = actionGroupsFromHosts(params)
	}
	if err != nil {
		return nil, err
	}

	result := &Ydb_Maintenance.MaintenanceTaskResult{}
	c.logger.Debug("Invoke CreateMaintenanceTask method")
	_, err = c.executeMaintenanceOperation(result,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			return cl.CreateMaintenanceTask(ctx, request)
		},
	)
	if err != nil {
		return result, err
	}
	return result, nil
}

func (c *defaultCMSClient) RefreshMaintenanceTask(taskID string) (MaintenanceTask, error) {
	result := Ydb_Maintenance.MaintenanceTaskResult{}
	c.logger.Debug("Invoke RefreshMaintenanceTask method")
	_, err := c.executeMaintenanceOperation(&result,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			return cl.RefreshMaintenanceTask(ctx, &Ydb_Maintenance.RefreshMaintenanceTaskRequest{
				OperationParams: c.connectionsFactory.OperationParams(),
				TaskUid:         taskID,
			})
		},
	)
	if err != nil {
		return nil, err
	}

	return &result, nil
}

func (c *defaultCMSClient) DropMaintenanceTask(taskID string) (string, error) {
	c.logger.Debug("Invoke DropMaintenanceTask method")
	op, err := c.executeMaintenanceOperation(nil,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			return cl.DropMaintenanceTask(ctx, &Ydb_Maintenance.DropMaintenanceTaskRequest{
				OperationParams: c.connectionsFactory.OperationParams(),
				TaskUid:         taskID,
			})
		},
	)
	if err != nil {
		return "", err
	}

	return op.Status.String(), nil
}

func (c *defaultCMSClient) CompleteAction(actionIds []*Ydb_Maintenance.ActionUid) (*Ydb_Maintenance.ManageActionResult, error) {
	result := Ydb_Maintenance.ManageActionResult{}
	c.logger.Debug("Invoke CompleteAction method")
	_, err := c.executeMaintenanceOperation(&result,
		func(ctx context.Context, cl Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error) {
			return cl.CompleteAction(ctx, &Ydb_Maintenance.CompleteActionRequest{
				OperationParams: c.connectionsFactory.OperationParams(),
				ActionUids:      actionIds,
			})
		},
	)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *defaultCMSClient) executeMaintenanceOperation(
	out proto.Message,
	method func(context.Context, Ydb_Maintenance_V1.MaintenanceServiceClient) (client.OperationResponse, error),
) (*Ydb_Operations.Operation, error) {
	return c.executeOperation(out, func(ctx context.Context, cc *grpc.ClientConn) (client.OperationResponse, error) {
		cl := Ydb_Maintenance_V1.NewMaintenanceServiceClient(cc)
		return method(ctx, cl)
	})
}

func (c *defaultCMSClient) executeCMSOperation(
	out proto.Message,
	method func(context.Context, Ydb_Cms_V1.CmsServiceClient) (client.OperationResponse, error),
) (*Ydb_Operations.Operation, error) {
	return c.executeOperation(out, func(ctx context.Context, cc *grpc.ClientConn) (client.OperationResponse, error) {
		cl := Ydb_Cms_V1.NewCmsServiceClient(cc)
		return method(ctx, cl)
	})
}

func (c *defaultCMSClient) executeOperation(
	out proto.Message,
	method func(context.Context, *grpc.ClientConn) (client.OperationResponse, error),
) (*Ydb_Operations.Operation, error) {
	op, err := utils.WrapWithRetries(c.ctx, defaultRetryCount, func() (*Ydb_Operations.Operation, error) {
		callCtx, cancelTimeout := context.WithTimeout(c.ctx, c.connectionsFactory.CallTimeout())
		defer cancelTimeout()
		callCtx, cancel, err := c.credentialsProvider.ContextWithAuth(callCtx)
		if err != nil {
			return nil, fmt.Errorf("acquire YDB credentials: %w", err)
		}
		defer cancel()

		cc, err := c.connectionsFactory.Create()
		if err != nil {
			return nil, err
		}
		defer func() {
			_ = cc.Close()
		}()

		r, err := method(callCtx, cc)
		if err != nil {
			c.logger.Debugf("Invocation error: %+v", err)
			return nil, err
		}
		op := r.GetOperation()
		utils.LogOperation(c.logger, op)
		return op, nil
	})
	if err != nil {
		// Normalize gRPC cancellation for callers using errors.Is.
		if ctxErr := c.ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}

	if op.Status != Ydb.StatusIds_SUCCESS {
		return op, operationErrorFromOperation(op)
	}

	if out == nil {
		return op, nil
	}

	if err := op.Result.UnmarshalTo(out); err != nil {
		return op, err
	}

	return op, nil
}

func (c *defaultCMSClient) Close() error {
	return nil
}
