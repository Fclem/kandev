package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/kandev/kandev/internal/agentctl/server/instance"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
)

func (s *Server) handleTeardownInventory(c *gin.Context) {
	c.JSON(http.StatusOK, s.procMgr.TeardownInventory())
}

func (s *Server) handleGuardedStop(c *gin.Context) {
	s.handleGuardedTeardown(c, false)
}

func (s *Server) handleGuardedStopSeal(c *gin.Context) {
	s.handleGuardedTeardown(c, true)
}

func (s *Server) handleGuardedTeardown(c *gin.Context, seal bool) {
	var request types.TeardownRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{errKey: "invalid teardown request"})
		return
	}
	var (
		result types.TeardownResult
		err    error
	)
	if seal {
		result, err = s.procMgr.SealGuardedStop(c.Request.Context(), request)
	} else {
		result, err = s.procMgr.GuardedStop(c.Request.Context(), request)
	}
	writeGuardedTeardown(c, result, err)
}

func writeGuardedTeardown(c *gin.Context, result types.TeardownResult, err error) {
	switch {
	case err == nil:
		c.JSON(http.StatusOK, result)
	case errors.Is(err, instance.ErrDisposalUnknown):
		c.JSON(http.StatusNotFound, gin.H{errKey: err.Error()})
	case errors.Is(err, process.ErrTeardownSealed):
		c.JSON(http.StatusConflict, result)
	case errors.Is(err, process.ErrTeardownInvalid):
		c.JSON(http.StatusBadRequest, gin.H{errKey: err.Error()})
	case errors.Is(err, process.ErrTeardownTargetMismatch), errors.Is(err, process.ErrManagerStopping):
		c.JSON(http.StatusConflict, gin.H{errKey: err.Error()})
	default:
		_ = c.Error(err)
		c.JSON(http.StatusInternalServerError, gin.H{errKey: "guarded teardown failed"})
	}
}

func (m *ControlServer) handleGuardedDispose(c *gin.Context) {
	var request types.TeardownRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{errKey: "invalid disposal request"})
		return
	}
	result, err := m.instMgr.DisposeGuarded(c.Request.Context(), c.Param("id"), request)
	writeGuardedTeardown(c, result, err)
}

func (m *ControlServer) handleGuardedDisposeAck(c *gin.Context) {
	var request types.TeardownRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{errKey: "invalid disposal acknowledgement"})
		return
	}
	if err := m.instMgr.AckDisposalReceipt(c.Param("id"), request); err != nil {
		writeGuardedTeardown(c, types.TeardownResult{}, err)
		return
	}
	c.Status(http.StatusNoContent)
}
