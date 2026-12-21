package rolling

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/ydb-platform/ydb-go-genproto/draft/protos/Ydb_Maintenance"
	"go.uber.org/zap"

	"github.com/ydb-platform/ydbops/internal/collections"
	"github.com/ydb-platform/ydbops/pkg/client/cms"
	"github.com/ydb-platform/ydbops/pkg/client/discovery"
	"github.com/ydb-platform/ydbops/pkg/prettyprint"
	"github.com/ydb-platform/ydbops/pkg/rolling/restarters"
	"github.com/ydb-platform/ydbops/pkg/utils"
)

type Rolling struct {
	cms       cms.Client
	discovery discovery.Client

	logger    *zap.SugaredLogger
	state     *state
	opts      *RestartOptions
	restarter restarters.Restarter

	// TODO jorres@: maybe turn this into a local `map`
	// variable in `processActionGroupStates`
	completedActions []*Ydb_Maintenance.ActionUid
	mu               sync.RWMutex
}

type MajorToMinors map[int]map[int]bool

type state struct {
	knownVersions                  MajorToMinors
	nodes                          map[uint32]*Ydb_Maintenance.Node
	inactiveNodes                  map[uint32]*Ydb_Maintenance.Node
	tenantNameToNodeIds            map[string][]uint32
	retriesMadeForNode             map[uint32]int
	tenants                        []string
	userSID                        string
	unreportedButFinishedActionIds []string
	restartTaskUID                 string
	alreadyRestartedNodes          int
	totalFilteredNodes             int
}

const (
	RestartTaskPrefix         = "rolling-restart-"
	maintenanceCleanupTimeout = 30 * time.Second
)

var errNodeRestartFailed = errors.New("failed to restart node")

type Executer interface {
	Execute() error
}

type executer struct {
	cmsClient       cms.Client
	discoveryClient discovery.Client
	opts            *RestartOptions
	logger          *zap.SugaredLogger
	restarter       restarters.Restarter
}

func NewExecuter(
	opts *RestartOptions,
	logger *zap.SugaredLogger,
	cmsClient cms.Client,
	discoveryClient discovery.Client,
	rst restarters.Restarter,
) Executer {
	return &executer{
		cmsClient:       cmsClient,
		discoveryClient: discoveryClient,
		logger:          logger,
		restarter:       rst,
		opts:            opts, // TODO(shmel1k@): create own options
	}
}

func (e *executer) Execute() error {
	r := &Rolling{
		cms:       e.cmsClient,
		discovery: e.discoveryClient,
		logger:    e.logger,
		opts:      e.opts,
		restarter: e.restarter,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if e.opts.CleanupOnExit {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		e.logger.Infof("Set up signal interception for SIGINT and SIGTERM")
	}

	r.cms.SetContext(ctx)

	e.logger.Info("Start rolling restart")
	err := r.DoRestart(ctx)
	if err != nil {
		e.logger.Errorf("Failed to complete restart: %+v", err)
		return err
	}

	e.logger.Info("Restart completed successfully")
	return nil
}

func (r *Rolling) DoRestart(ctx context.Context) (err error) {
	state, err := r.prepareState()
	if err != nil {
		return err
	}
	r.state = state

	if err = r.cleanupRollingRestart(); err != nil {
		return err
	}

	nodesToRestart, err := r.selectNodesForRestart()
	if err != nil {
		return err
	}

	nodesToRestart = r.orderNodesForRestart(nodesToRestart)

	excludedNodes := 0
	for _, node := range nodesToRestart {
		if _, present := r.state.inactiveNodes[node.NodeId]; present {
			excludedNodes++
			r.logger.Warn(
				"the node with nodeId: %v and host: %s is currently down and will be excluded from restart",
				node.Host,
				node.NodeId,
			)
		}
	}

	if len(nodesToRestart)-excludedNodes == 0 {
		r.logger.Warn("There are no nodes that satisfy the specified filters")
		return nil
	}

	taskParams := cms.MaintenanceTaskParams{
		TaskUID:          r.state.restartTaskUID,
		AvailabilityMode: r.opts.GetAvailabilityMode(),
		Priority:         int32(r.opts.Priority),
		Duration:         r.opts.GetRestartDuration(len(nodesToRestart)),
		ScopeType:        cms.NodeScope,
		TaskType:         cms.LockTask,
		Nodes:            nodesToRestart,
	}

	// Register cleanup before the RPC: CMS may accept the task even if the
	// response is lost on cancellation. cmsWaitingLoop joins all workers before
	// returning, so no node restart is still using this lock when it is dropped.
	defer func() {
		if err == nil {
			return
		}
		var drainErr *drainError
		if !errors.As(err, &drainErr) && !errors.Is(err, errNodeRestartFailed) && (ctx.Err() == nil || !r.opts.CleanupOnExit) {
			return
		}
		if cleanupErr := r.cleanupMaintenanceTask(ctx, taskParams.TaskUID); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()

	task, err := r.cms.CreateMaintenanceTask(taskParams)
	if err != nil {
		return fmt.Errorf("failed to create maintenance task: %w", err)
	}

	r.state.totalFilteredNodes = len(nodesToRestart)

	return r.cmsWaitingLoop(ctx, task)
}

func (r *Rolling) selectNodesForRestart() ([]*Ydb_Maintenance.Node, error) {
	nodeIds, errIds := utils.GetNodeIds(r.opts.Hosts)
	nodeFQDNs, errFqdns := utils.GetNodeFQDNs(r.opts.Hosts)
	if errIds != nil && errFqdns != nil {
		return nil, fmt.Errorf(
			"TODO parsing both in id mode and in fqdn mode failed: (%w), (%w)",
			errIds,
			errFqdns,
		)
	}

	return r.restarter.Filter(
		restarters.FilterNodeParams{
			SelectedTenants:     r.opts.TenantList,
			SelectedNodeIds:     nodeIds,
			SelectedHosts:       nodeFQDNs,
			SelectedDatacenters: r.opts.Datacenters,
			StartedTime:         r.opts.StartedTime,
			Version:             r.opts.VersionSpec,
			ExcludeHosts:        r.opts.ExcludeHosts,
			MaxStaticNodeID:     uint32(r.opts.MaxStaticNodeID),
		},
		restarters.ClusterNodesInfo{
			TenantToNodeIds: r.state.tenantNameToNodeIds,
			AllNodes:        collections.Values(r.state.nodes),
		},
	), nil
}

func (r *Rolling) orderNodesForRestart(nodes []*Ydb_Maintenance.Node) []*Ydb_Maintenance.Node {
	if r.opts.TenantsInflight > 0 && len(nodes) > 0 && nodes[0].GetDynamic() != nil {
		r.logger.Debugf("ordering tenant nodes by tenant round-robin")
		return orderTenantNodesRoundRobin(nodes)
	}

	return restarters.SortByRackLocation(nodes, r.logger)
}

func orderTenantNodesRoundRobin(nodes []*Ydb_Maintenance.Node) []*Ydb_Maintenance.Node {
	sortedNodes := slices.Clone(nodes)
	sort.Slice(sortedNodes, func(i, j int) bool {
		return sortedNodes[i].GetNodeId() < sortedNodes[j].GetNodeId()
	})

	groups := make(map[string][]*Ydb_Maintenance.Node)
	tenants := make([]string, 0)
	for _, node := range sortedNodes {
		tenant := node.GetDynamic().GetTenant()
		if _, exists := groups[tenant]; !exists {
			tenants = append(tenants, tenant)
		}
		groups[tenant] = append(groups[tenant], node)
	}

	ordered := make([]*Ydb_Maintenance.Node, 0, len(nodes))
	for round := 0; len(ordered) < len(nodes); round++ {
		for _, tenant := range tenants {
			if round < len(groups[tenant]) {
				ordered = append(ordered, groups[tenant][round])
			}
		}
	}

	return ordered
}

func (r *Rolling) cmsWaitingLoop(ctx context.Context, task cms.MaintenanceTask) error {
	var (
		err    error
		taskID = task.GetTaskUid()
		delay  = time.Duration(r.opts.CMSQueryInterval) * time.Second
	)

	r.logger.Infof("Maintenance task %v, processing loop started", taskID)
	for {
		if task != nil {
			r.logTask(task)

			if task.GetRetryAfter() != nil {
				retryTime := task.GetRetryAfter().AsTime()
				r.logger.Debugf("Task has retry after attribute: %s", retryTime.Format(time.DateTime))
			}

			completed, processErr := r.processActionGroupStates(ctx, task.GetActionGroupStates())
			if processErr != nil {
				return processErr
			}
			if completed {
				break
			}
		}

		r.logger.Infof("Wait next %s delay before refreshing maintenance task in CMS", delay)

		if err = waitOrCancel(ctx, delay); err != nil {
			return err
		}

		r.logger.Infof("Refresh maintenance task with id: %s", taskID)
		task, err = r.cms.RefreshMaintenanceTask(taskID)
		if err != nil {
			r.logger.Warnf("Failed to refresh maintenance task: %+v", err)
			continue
		}

		// NOTE: compatibility check will not fire if rolling restart just
		// finished restarting last nodes. It will only fire when some
		// nodes still remain and we are waiting for CMS anyway.

		// But since 99 out of 100 times we want to rolling-restart more than
		// 1 node, this check will fire at least once and it would be enough.

		// In other words, if the whole cluster has restarted without
		// compatibility issues, we don't want to force the user to wait extra
		// tens of seconds after last iteration to simply check compatibility
		// issues once more. We better exit quickly.
		if !r.opts.SuppressCompatibilityCheck {
			incompatible := r.tryDetectCompatibilityIssues()

			// if error is retryExceeded, just keep trying - maybe you have been asking CMS
			// from a node that has just been restarted, and it's okay.
			if incompatible != nil && !errors.Is(incompatible, &utils.RetryExceededError{}) {
				return incompatible
			}
		}
	}

	r.logger.Infof("Maintenance task processing loop completed")
	return nil
}

func (r *Rolling) handleRestartStatus(ctx context.Context, statuses <-chan restartStatus, expectedRestarts int) error {
	for i := 0; i < expectedRestarts; i++ {
		select {
		case <-ctx.Done():
			// if we caught cancellation here, we will close the done channel of restartHandler as soon as this function
			// exits, restartHandler will exit as well
			return context.Cause(ctx)
		case st := <-statuses:
			if st.err == nil {
				r.atomicRememberComplete(st.as.GetActionUid())
				continue
			}

			var drainErr *drainError
			if errors.As(st.err, &drainErr) {
				return st.err
			}
			retriesUntilNow := r.state.retriesMadeForNode[st.nodeID]
			r.state.retriesMadeForNode[st.nodeID]++

			r.logger.Warnf(
				"Failed to restart node with id: %d, attempt number %v, because of: %s",
				st.nodeID,
				retriesUntilNow,
				st.err.Error(),
			)

			if retriesUntilNow+1 == r.opts.RestartRetryNumber {
				return fmt.Errorf("%w %d on attempt %d: %w", errNodeRestartFailed, st.nodeID, retriesUntilNow+1, st.err)
			}
		}
	}
	return nil
}

func (r *Rolling) getPerformedActions(actions []*Ydb_Maintenance.ActionGroupStates) []*Ydb_Maintenance.ActionGroupStates {
	r.logger.Debugf("Unfiltered ActionGroupStates: %v", actions)

	var actionStatesBuf bytes.Buffer
	performed := collections.FilterBy(actions,
		func(gs *Ydb_Maintenance.ActionGroupStates) bool {
			st := gs.ActionStates[0]
			if st.Status == Ydb_Maintenance.ActionState_ACTION_STATUS_PERFORMED {
				return true
			}

			details := st.GetDetails()
			if details != "" {
				actionStatesBuf.WriteString(st.GetDetails())
				actionStatesBuf.WriteString("\n")
			}
			return false
		},
	)

	if len(performed) == 0 {
		msg := actionStatesBuf.String()
		if len(msg) == 0 {
			msg = "<CMS does not support reporting details in this YDB version yet>"
		}

		r.logger.Info("No actions can be taken yet, CMS didn't move any actions to PERFORMED because of: ", msg)
	}

	return performed
}

func (r *Rolling) processActionGroupStates(ctx context.Context, actions []*Ydb_Maintenance.ActionGroupStates) (bool, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	performed := r.getPerformedActions(actions)
	if len(performed) == 0 {
		return false, nil
	}

	r.logger.Infof("%d ActionGroupStates moved to PERFORMED, will restart now...", len(performed))

	r.completedActions = []*Ydb_Maintenance.ActionUid{}

	chSize := r.opts.NodesInflight
	if r.opts.TenantsInflight > 0 {
		chSize *= r.opts.TenantsInflight
	}

	statusCh := make(chan restartStatus, chSize)
	done := make(chan error, 1)

	filteredActions := make([]*Ydb_Maintenance.ActionGroupStates, 0, len(performed))
	expectedRestarts := 0
	for _, gs := range performed {
		as := gs.ActionStates[0]
		lock := as.Action.GetLockAction()
		if lock == nil {
			panic(fmt.Sprintf("unexpected non-lock action type in processActionGroupStates: %v", as.Action))
		}
		node := r.state.nodes[lock.Scope.GetNodeId()]
		if r.atomicHasActionInUnreported(as.GetActionUid().GetActionId()) {
			r.mu.Lock()
			r.completedActions = append(r.completedActions, as.ActionUid)
			r.mu.Unlock()

			r.logger.Debugf(
				"Node id %v already restarted, but CompleteAction failed on last iteration, "+
					"so CMS does not know it is complete yet.",
				node.NodeId,
			)
			continue
		}
		expectedRestarts++
		filteredActions = append(filteredActions, gs)
	}

	go func() {
		err := r.handleRestartStatus(ctx, statusCh, expectedRestarts)
		if err != nil {
			cancel(err)
			err = context.Cause(ctx)
		}
		done <- err
	}()

	r.dispatchActions(ctx, filteredActions, statusCh, cancel)

	if err := <-done; err != nil {
		return false, err
	}

	return r.completeRestartActions(ctx, len(actions)), nil
}

func (r *Rolling) completeRestartActions(ctx context.Context, actionCount int) bool {
	// Report completed work even if the restart was interrupted.
	// Keep the shared client context intact for subsequent maintenance task refreshes.
	result, err := r.cms.WithContext(context.WithoutCancel(ctx)).CompleteAction(r.completedActions)
	if err != nil {
		r.logger.Warnf("Failed to complete action: %+v", err)
		return false
	}
	r.logCompleteResult(result)
	r.state.unreportedButFinishedActionIds = []string{}

	restartCompleted := actionCount == len(result.ActionStatuses)

	return restartCompleted
}

func (r *Rolling) dispatchActions(ctx context.Context, actions []*Ydb_Maintenance.ActionGroupStates, statusCh chan restartStatus, cancel context.CancelCauseFunc) {
	if slices.ContainsFunc(actions, r.isStorageNodeActionGroupState) {
		r.logger.Debugf("ignoring tenants-inflight. dispatching all storage nodes")
		r.dispatchAll(ctx, actions, statusCh, cancel)

		return
	}

	if r.opts.TenantsInflight > 0 {
		r.dispatchByTenant(ctx, actions, statusCh, cancel)
	} else {
		r.dispatchAll(ctx, actions, statusCh, cancel)
	}
}

func (r *Rolling) dispatchAll(ctx context.Context, actions []*Ydb_Maintenance.ActionGroupStates, statusCh chan restartStatus, cancel context.CancelCauseFunc) {
	handler := newRestartHandler(
		ctx,
		r.logger,
		r.restarter,
		r.opts.NodesInflight,
		r.opts.DelayBetweenRestarts,
		r.state.nodes,
		statusCh,
	)
	handler.restartNode = func(ctx context.Context, node *Ydb_Maintenance.Node) error {
		return r.restartNode(ctx, node, cancel)
	}
	handler.run()

	for _, gs := range actions {
		handler.push(gs)
	}

	handler.stop(true)
}

func (r *Rolling) dispatchByTenant(ctx context.Context, actions []*Ydb_Maintenance.ActionGroupStates, statusCh chan restartStatus, cancel context.CancelCauseFunc) {
	groups := collections.GroupByFunc(actions, r.getStateNodeTenant)

	sem := make(chan struct{}, r.opts.TenantsInflight)
	var wg sync.WaitGroup

	for tenantName, tenantActions := range groups {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(tenant string, actions []*Ydb_Maintenance.ActionGroupStates) {
			defer wg.Done()
			defer func() { <-sem }()

			r.logger.Infof("Starting a separate rolling instance for tenant %q (%d nodes)", tenant, len(actions))

			handler := newRestartHandler(
				ctx,
				r.logger,
				r.restarter,
				r.opts.NodesInflight,
				r.opts.DelayBetweenRestarts,
				r.state.nodes,
				statusCh,
			)
			handler.restartNode = func(ctx context.Context, node *Ydb_Maintenance.Node) error {
				return r.restartNode(ctx, node, cancel)
			}
			handler.run()

			for _, gs := range actions {
				handler.push(gs)
			}

			handler.stop(true)
		}(tenantName, tenantActions)
	}

	wg.Wait()
}

func (r *Rolling) atomicHasActionInUnreported(actionID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return collections.Contains(r.state.unreportedButFinishedActionIds, actionID)
}

func (r *Rolling) atomicRememberComplete(actionUID *Ydb_Maintenance.ActionUid) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.state.unreportedButFinishedActionIds = append(r.state.unreportedButFinishedActionIds, actionUID.ActionId)
	r.completedActions = append(r.completedActions, actionUID)
	r.state.alreadyRestartedNodes++
	r.logger.Infof("Total node progress: %v out of %v", r.state.alreadyRestartedNodes, r.state.totalFilteredNodes)
}

func (r *Rolling) prepareState() (*state, error) {
	nodes, err := r.cms.Nodes()

	inactiveNodes := collections.FilterBy(nodes, func(node *Ydb_Maintenance.Node) bool {
		return node.GetState() != Ydb_Maintenance.ItemState_ITEM_STATE_UP
	})

	activeNodes := collections.FilterBy(nodes, func(node *Ydb_Maintenance.Node) bool {
		return node.GetState() == Ydb_Maintenance.ItemState_ITEM_STATE_UP
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list available nodes: %w", err)
	}

	tenants, err := r.cms.Tenants()
	if err != nil {
		return nil, fmt.Errorf("failed to list available tenants: %w", err)
	}
	for _, tenant := range r.opts.TenantList {
		if !collections.Contains(tenants, tenant) {
			return nil, fmt.Errorf("tenant %s is not found in tenant list of this cluster", tenant)
		}
	}

	userSID, err := r.discovery.WhoAmI()
	if err != nil {
		return nil, fmt.Errorf("failed to determine the user SID: %w", err)
	}

	return &state{
		knownVersions:                  make(MajorToMinors),
		tenantNameToNodeIds:            utils.PopulateTenantToNodesMapping(activeNodes),
		tenants:                        tenants,
		userSID:                        userSID,
		nodes:                          collections.ToMap(activeNodes, func(n *Ydb_Maintenance.Node) uint32 { return n.NodeId }),
		inactiveNodes:                  collections.ToMap(inactiveNodes, func(n *Ydb_Maintenance.Node) uint32 { return n.NodeId }),
		retriesMadeForNode:             make(map[uint32]int),
		unreportedButFinishedActionIds: []string{},
		restartTaskUID:                 RestartTaskPrefix + uuid.New().String(),
		alreadyRestartedNodes:          0,
		totalFilteredNodes:             0,
	}, nil
}

func (r *Rolling) cleanupRollingRestart() error {
	r.logger.Debugf("Will cleanup all maintenance tasks...")

	previousTasks, err := r.cms.MaintenanceTasks(r.state.userSID)
	if err != nil {
		return fmt.Errorf("failed to list maintenance tasks with user id %v: %w", r.state.userSID, err)
	}

	for _, previousTaskUID := range previousTasks {
		_, err := r.cms.DropMaintenanceTask(previousTaskUID.GetTaskUid())
		if err != nil {
			return fmt.Errorf("failed to drop maintenance task: %w", err)
		}
	}
	return nil
}

// Cleanup must outlive cancellation of the restart, but remain bounded. Drop
// only the owned task rather than listing and deleting other maintenance work.
func (r *Rolling) cleanupMaintenanceTask(ctx context.Context, taskID string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maintenanceCleanupTimeout)
	defer cancel()
	if _, err := r.cms.WithContext(cleanupCtx).DropMaintenanceTask(taskID); err != nil {
		return fmt.Errorf("failed to drop maintenance task %s: %w", taskID, err)
	}
	return nil
}

func (r *Rolling) isStorageNodeActionGroupState(gs *Ydb_Maintenance.ActionGroupStates) bool {
	as := gs.ActionStates[0]
	lock := as.Action.GetLockAction()
	if lock == nil {
		panic(fmt.Sprintf("unexpected non-lock action type in isStorageNodeActionGroupState: %v", as.Action))
	}
	node := r.state.nodes[lock.Scope.GetNodeId()]
	return node.GetDynamic() == nil
}

func (r *Rolling) getStateNodeTenant(gs *Ydb_Maintenance.ActionGroupStates) string {
	as := gs.ActionStates[0]
	lock := as.Action.GetLockAction()
	if lock == nil {
		panic(fmt.Sprintf("unexpected non-lock action type in getStateNodeTenant: %v", as.Action))
	}
	node := r.state.nodes[lock.Scope.GetNodeId()]
	return node.GetDynamic().Tenant
}

func findLowHigh(minors map[int]bool) (low, high int) {
	low = math.MaxInt
	high = math.MinInt

	for minor := range minors {
		if minor < low {
			low = minor
		}
		if minor > high {
			high = minor
		}
	}

	return low, high
}

func checkWithinOneMajor(major int, minors map[int]bool, message *strings.Builder) {
	low, high := findLowHigh(minors)
	if high-low > 1 {
		fmt.Fprintf(message, "%v-%v with %v-%v, minors too far\n", major, high, major, low)
	}
}

func checkWithPreviousMajors(curMajor int, knownVersions MajorToMinors, message *strings.Builder) {
	for prevMajor, prevMinors := range knownVersions {
		if prevMajor >= curMajor {
			continue
		}

		prevLow, prevHigh := findLowHigh(prevMinors)
		if prevLow != prevHigh {
			fmt.Fprintf(message, "%v major is incompatible with %v-%v\n", curMajor, prevMajor, prevLow)
		}
	}
}

func (r *Rolling) tryDetectCompatibilityIssues() error {
	nodes, err := r.cms.Nodes()
	if err != nil {
		return fmt.Errorf("failed to fetch nodes while checking for compatibility issues: %w", err)
	}

	unknownVersionNodes := 0
	for _, node := range nodes {
		major, minor, _, err := utils.ParseMajorMinorPatchFromVersion(node.Version)
		if err == nil {
			if _, exists := r.state.knownVersions[major]; !exists {
				r.state.knownVersions[major] = make(map[int]bool)
			}
			r.state.knownVersions[major][minor] = true
		} else {
			unknownVersionNodes++
		}
	}

	var message strings.Builder

	for major, minors := range r.state.knownVersions {
		checkWithinOneMajor(major, minors, &message)
		checkWithPreviousMajors(major, r.state.knownVersions, &message)
	}

	if message.Len() > 0 {
		return fmt.Errorf(
			`your invocation introduced incompatibility between nodes. Nodes must not differ by more than one major.
			Please STOP restarting and check the connectivity between nodes on different versions.
			Triggered this check: %s.
			Range of versions found: %v.
			If you are absolutely sure in what you are doing, see --suppress-compat-check`,
			message.String(), r.state.knownVersions,
		)
	}

	if unknownVersionNodes > 0 {
		r.logger.Warnf(
			`No incompatible versions have been detected. However, %v nodes reported unparsable versions.
			You may have introduced incompatible versions to the cluster`, unknownVersionNodes,
		)
	}

	return nil
}

func (r *Rolling) logTask(task cms.MaintenanceTask) {
	r.logger.Debugf("Maintenance task result:\n%s", prettyprint.TaskToString(task))
}

func (r *Rolling) logCompleteResult(result *Ydb_Maintenance.ManageActionResult) {
	if result == nil {
		return
	}

	r.logger.Debugf("Manage action result:\n%s", prettyprint.ResultToString(result))
}

func waitOrCancel(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
	}

	return nil
}
