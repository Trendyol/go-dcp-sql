package dcpsql

import (
	"github.com/Trendyol/go-dcp-sql/sql/bulk"
)

type DcpEventHandler struct {
	bulk           *bulk.Bulk
	isShuttingDown func() bool
}

func (h *DcpEventHandler) drainAndCommitSafe() {
	if h == nil || h.bulk == nil {
		return
	}
	if fatal := h.bulk.DrainErr(); fatal == nil {
		h.bulk.FlushPendingCommit()
	}
}

func (h *DcpEventHandler) drainAndCommitRebalance() {
	if h == nil || h.bulk == nil {
		return
	}
	if fatal := h.bulk.DrainErr(); fatal != nil {
		if !h.bulk.IsClosed() && !h.bulk.IsStopping() {
			if taken := h.bulk.TakeFatalErr(); taken != nil {
				panic(taken)
			}
			panic(fatal)
		}
		return
	}
	h.bulk.FlushPendingCommit()
}

func (h *DcpEventHandler) BeforeRebalanceStart() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.SetForceCommit(true)
	h.drainAndCommitRebalance()
}

func (h *DcpEventHandler) AfterRebalanceStart() {
	h.drainAndCommitRebalance()
}

func (h *DcpEventHandler) BeforeRebalanceEnd() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.SetForceCommit(true)
	h.drainAndCommitRebalance()
}

func (h *DcpEventHandler) AfterRebalanceEnd() {
	if h == nil || h.bulk == nil {
		return
	}
	if !h.bulk.IsShuttingDown() && (h.isShuttingDown == nil || !h.isShuttingDown()) {
		h.bulk.SetForceCommit(false)
	}
}

func (h *DcpEventHandler) BeforeStreamStart() {
	if h == nil || h.bulk == nil {
		return
	}
	if !h.bulk.IsShuttingDown() && (h.isShuttingDown == nil || !h.isShuttingDown()) {
		h.bulk.SetStopping(false)
		h.bulk.SetForceCommit(false)
		if fatal := h.bulk.TakeFatalErr(); fatal != nil {
			panic(fatal)
		}
	}
	h.bulk.PrepareEndRebalancing()
}

func (h *DcpEventHandler) AfterStreamStart() {
}

func (h *DcpEventHandler) BeforeStreamStop() {
	if h == nil || h.bulk == nil {
		return
	}
	h.bulk.SetStopping(true)
	h.bulk.SetForceCommit(true)
	h.drainAndCommitSafe()
}

func (h *DcpEventHandler) AfterStreamStop() {
}
