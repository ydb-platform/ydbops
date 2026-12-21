package rolling

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/ydb-platform/ydb-go-genproto/draft/protos/Ydb_Maintenance"
	"go.uber.org/zap"
)

func TestRolling(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Rolling Suite")
}

func performedLock(nodeID uint32) *Ydb_Maintenance.ActionGroupStates {
	return &Ydb_Maintenance.ActionGroupStates{ActionStates: []*Ydb_Maintenance.ActionState{{
		ActionUid: &Ydb_Maintenance.ActionUid{TaskUid: "restart", ActionId: strconv.Itoa(int(nodeID))},
		Status:    Ydb_Maintenance.ActionState_ACTION_STATUS_PERFORMED,
		Action: &Ydb_Maintenance.Action{Action: &Ydb_Maintenance.Action_LockAction{LockAction: &Ydb_Maintenance.LockAction{
			Scope: &Ydb_Maintenance.ActionScope{Scope: &Ydb_Maintenance.ActionScope_NodeId{NodeId: nodeID}},
		}}},
	}}}
}

func TestRestartRetryLimit(t *testing.T) {
	sshErr := errors.New("exit status 88")
	for _, tc := range []struct {
		name        string
		limit       int
		wantCalls   int
		wantSuccess bool
		queuedNode  bool
	}{
		{name: "succeeds on retry", limit: 2, wantCalls: 2, wantSuccess: true},
		{name: "exhausts attempts", limit: 2, wantCalls: 2},
		{name: "zero disables retries", limit: 0, wantCalls: 1},
		{name: "stops before the next node without a delay", limit: 1, wantCalls: 1, queuedNode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			nodes := map[uint32]*Ydb_Maintenance.Node{1: {NodeId: 1}}
			task := &Ydb_Maintenance.MaintenanceTaskResult{
				TaskUid:           "restart",
				ActionGroupStates: []*Ydb_Maintenance.ActionGroupStates{performedLock(1)},
			}
			if tc.queuedNode {
				nodes[2] = &Ydb_Maintenance.Node{NodeId: 2}
				task.ActionGroupStates = append(task.ActionGroupStates, performedLock(2))
			}
			rst := &drainRestarter{err: sshErr}
			rst.before = func() {
				if tc.wantSuccess && rst.calls == 1 {
					rst.err = nil
				}
			}
			r := &Rolling{
				cms: &batchContextCMS{ctx: ctx, nextTask: task}, restarter: rst, logger: zap.NewNop().Sugar(),
				opts: &RestartOptions{NodesInflight: 1, RestartRetryNumber: tc.limit, SuppressCompatibilityCheck: true},
				state: &state{
					nodes:              nodes,
					retriesMadeForNode: make(map[uint32]int),
					totalFilteredNodes: len(nodes),
				},
			}
			err := r.cmsWaitingLoop(ctx, task)
			if rst.calls != tc.wantCalls {
				t.Fatalf("restart calls = %d, want %d", rst.calls, tc.wantCalls)
			}
			if tc.wantSuccess {
				if err != nil || r.state.alreadyRestartedNodes != 1 {
					t.Fatalf("completed = %d, error = %v", r.state.alreadyRestartedNodes, err)
				}
			} else if !errors.Is(err, sshErr) || r.state.alreadyRestartedNodes != 0 || len(r.completedActions) != 0 {
				t.Fatalf("completed = %d, actions = %v, error = %v", r.state.alreadyRestartedNodes, r.completedActions, err)
			}
		})
	}
}

func testTenantNode(nodeID uint32, tenant string) *Ydb_Maintenance.Node {
	return &Ydb_Maintenance.Node{
		NodeId: nodeID,
		Type: &Ydb_Maintenance.Node_Dynamic{
			Dynamic: &Ydb_Maintenance.Node_DynamicNode{
				Tenant: tenant,
			},
		},
	}
}

func nodeIDs(nodes []*Ydb_Maintenance.Node) []uint32 {
	ids := make([]uint32, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.GetNodeId())
	}
	return ids
}

var _ = Describe("Tenant restart node ordering", func() {
	It("round-robins tenant nodes after sorting by node id", func() {
		nodes := []*Ydb_Maintenance.Node{
			testTenantNode(1, "tenant-a"),
			testTenantNode(2, "tenant-a"),
			testTenantNode(3, "tenant-a"),
			testTenantNode(10, "tenant-b"),
			testTenantNode(11, "tenant-b"),
			testTenantNode(20, "tenant-c"),
		}

		ordered := orderTenantNodesRoundRobin(nodes)

		Expect(nodeIDs(ordered)).To(Equal([]uint32{1, 10, 20, 2, 11, 3}))
	})

	It("uses tenant round-robin for restart ordering when tenants-inflight is set", func() {
		rolling := &Rolling{
			logger: zap.NewNop().Sugar(),
			opts: &RestartOptions{
				TenantsInflight: 10,
			},
		}
		nodes := []*Ydb_Maintenance.Node{
			testTenantNode(1, "tenant-a"),
			testTenantNode(2, "tenant-a"),
			testTenantNode(3, "tenant-a"),
			testTenantNode(10, "tenant-b"),
			testTenantNode(11, "tenant-b"),
			testTenantNode(20, "tenant-c"),
		}

		ordered := rolling.orderNodesForRestart(nodes)

		Expect(nodeIDs(ordered)).To(Equal([]uint32{1, 10, 20, 2, 11, 3}))
	})
})
