package rolling

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ydb-platform/ydb-go-genproto/draft/protos/Ydb_Maintenance"
	"go.uber.org/zap"

	"github.com/ydb-platform/ydbops/pkg/rolling/restarters"
)

type restartStatus struct {
	nodeID uint32
	as     *Ydb_Maintenance.ActionState
	err    error
	resume chan struct{}
}

type restartHandler struct {
	ctx         context.Context
	logger      *zap.SugaredLogger
	queue       chan *Ydb_Maintenance.ActionGroupStates
	restarter   restarters.Restarter
	statusCh    chan<- restartStatus
	restartNode func(context.Context, *Ydb_Maintenance.Node) error

	// TODO(shmel1k@): probably, not needed here.
	nodes map[uint32]*Ydb_Maintenance.Node

	wg sync.WaitGroup

	nodesInflight        int
	delayBetweenRestarts time.Duration
}

func (rh *restartHandler) push(state *Ydb_Maintenance.ActionGroupStates) {
	select {
	case <-rh.ctx.Done():
		return
	case rh.queue <- state:
	}
}

func (rh *restartHandler) run() {
	for i := 0; i < rh.nodesInflight; i++ {
		rh.wg.Add(1)
		go rh.runWorker()
	}
}

func (rh *restartHandler) runWorker() {
	defer rh.wg.Done()

	for {
		select {
		case <-rh.ctx.Done():
			return
		case gs, ok := <-rh.queue:
			if !ok {
				return
			}

			as := gs.ActionStates[0]
			lock := as.Action.GetLockAction()
			if lock == nil {
				panic(fmt.Sprintf("unexpected non-lock action type in restartHandler: %v", as.Action))
			}
			node := rh.nodes[lock.Scope.GetNodeId()]

			rh.logger.Debugf("Restart node with id: %d", node.GetNodeId())

			if rh.ctx.Err() != nil {
				return
			}
			var err error
			if rh.restartNode != nil {
				err = rh.restartNode(rh.ctx, node)
			} else {
				err = rh.restarter.RestartNode(node)
			}
			if !rh.reportStatus(restartStatus{nodeID: lock.Scope.GetNodeId(), as: as, err: err}) {
				return
			}
			select {
			case <-rh.ctx.Done():
				return
			case <-time.After(rh.delayBetweenRestarts):
				continue
			}
		}
	}
}

func (rh *restartHandler) reportStatus(st restartStatus) bool {
	// On failure, wait for the retry decision before taking another node,
	// even when the delay between restarts is zero.
	if st.err != nil {
		st.resume = make(chan struct{})
	}
	select {
	case <-rh.ctx.Done():
		return false
	case rh.statusCh <- st:
	}
	if st.resume == nil {
		return true
	}
	select {
	case <-rh.ctx.Done():
		return false
	case <-st.resume:
		return true
	}
}

func (rh *restartHandler) stop(waitForDelay bool) {
	close(rh.queue)
	if waitForDelay {
		rh.wg.Wait()
	}
}

func newRestartHandler(
	ctx context.Context,
	logger *zap.SugaredLogger,
	restarter restarters.Restarter,
	nodesInflight int,
	delayBetweenRestarts time.Duration,
	nodes map[uint32]*Ydb_Maintenance.Node,
	statusCh chan<- restartStatus,
) *restartHandler {
	return &restartHandler{
		ctx:                  ctx,
		logger:               logger,
		restarter:            restarter,
		queue:                make(chan *Ydb_Maintenance.ActionGroupStates),
		statusCh:             statusCh,
		nodesInflight:        nodesInflight,
		nodes:                nodes,
		delayBetweenRestarts: delayBetweenRestarts,
	}
}
