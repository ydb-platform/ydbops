package rolling

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ydb-platform/ydb-go-genproto/draft/protos/Ydb_Maintenance"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ydb-platform/ydbops/pkg/client/cms"
)

func TestDrainCleanupFailureStopsRestart(t *testing.T) {
	for _, restartErr := range []error{nil, errors.New("restart failed")} {
		t.Run(fmt.Sprint(restartErr), func(t *testing.T) {
			cleanupErr := errors.New("drop failed")
			params := &cms.MaintenanceTaskParams{}
			dropped := false
			cl := &drainCMS{
				params: params, dropped: &dropped,
				status:   Ydb_Maintenance.ActionState_ACTION_STATUS_PERFORMED,
				dropTask: func(context.Context, string) error { return cleanupErr },
			}
			rst := &drainRestarter{err: restartErr}
			core, logs := observer.New(zap.ErrorLevel)
			r := &Rolling{
				cms: cl, restarter: rst, logger: zap.New(core).Sugar(),
				opts:  &RestartOptions{WithDrain: true, DrainWaitTimeout: time.Second, NodesInflight: 1, RestartRetryNumber: 3},
				state: &state{restartTaskUID: "restart", nodes: map[uint32]*Ydb_Maintenance.Node{}, retriesMadeForNode: map[uint32]int{}},
			}
			var actions []*Ydb_Maintenance.ActionGroupStates
			for _, id := range []uint32{1, 2} {
				r.state.nodes[id] = &Ydb_Maintenance.Node{NodeId: id}
				actions = append(actions, &Ydb_Maintenance.ActionGroupStates{ActionStates: []*Ydb_Maintenance.ActionState{{
					ActionUid: &Ydb_Maintenance.ActionUid{TaskUid: "restart", ActionId: fmt.Sprint(id)},
					Status:    Ydb_Maintenance.ActionState_ACTION_STATUS_PERFORMED,
					Action: &Ydb_Maintenance.Action{Action: &Ydb_Maintenance.Action_LockAction{LockAction: &Ydb_Maintenance.LockAction{
						Scope: &Ydb_Maintenance.ActionScope{Scope: &Ydb_Maintenance.ActionScope_NodeId{NodeId: id}},
					}}},
				}}})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// CompleteAction is deliberately not implemented by this mock: calling it fails the test.
			complete, err := r.processActionGroupStates(ctx, actions)
			var drainErr *drainError
			if complete || !errors.As(err, &drainErr) || !errors.Is(err, cleanupErr) {
				t.Fatalf("complete=%v error=%v", complete, err)
			}
			if restartErr != nil && !errors.Is(err, restartErr) {
				t.Fatalf("restart error lost: %v", err)
			}
			if rst.calls != 1 || !dropped || len(r.completedActions) != 0 || r.state.alreadyRestartedNodes != 0 {
				t.Fatalf("restarts=%d dropped=%v completed=%v", rst.calls, dropped, r.completedActions)
			}
			entries := logs.All()
			if len(entries) != 1 || !strings.Contains(entries[0].Message, params.TaskUID) ||
				!strings.Contains(entries[0].Message, "node 1") || !strings.Contains(entries[0].Message, cleanupErr.Error()) {
				t.Fatalf("missing cleanup error details: %+v", entries)
			}
		})
	}
}
