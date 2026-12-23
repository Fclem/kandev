package orchestrator

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/task/models"
	sqliterepo "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview43WorkspaceEnsureDoesNotOwnResetConversation(t *testing.T) {
	for _, entry := range []string{"manual", "on-enter"} {
		t.Run(entry, func(t *testing.T) {
			ctx := t.Context()
			repo := setupTestRepo(t)
			session := seedRowlessResetSession(t, repo, resetPredecessorNative)
			require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
				SessionID: session.ID, IncarnationID: session.QueueIncarnationID, Generation: 1,
				NativeSessionID: resetPredecessorNative, CreationReason: "native_started",
			}))
			svc := newLazyResetService(repo, session, &mockAgentManager{})
			assertIdleResetEntry(t, svc, session.ID, entry, true)
			mgr := newResetWorkspaceManager(t, repo, session)
			helper, err := mgr.GetOrEnsureExecution(ctx, session.ID)
			require.NoError(t, err)
			require.Empty(t, helper.AgentCommand)
			row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
			require.NoError(t, err)
			require.Equal(t, helper.ID, row.AgentExecutionID)
			require.Empty(t, row.ResumeToken)
			status, err := svc.GetTaskSessionStatus(ctx, session.TaskID, session.ID)
			require.NoError(t, err)
			require.True(t, status.NeedsResume && status.IsResumable, "workspace access must not consume the fresh-start authority")
			row.AgentExecutionID = "rotated-after-workspace-ensure"
			require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
			status, err = svc.GetTaskSessionStatus(ctx, session.TaskID, session.ID)
			require.NoError(t, err)
			require.False(t, status.IsResumable, "workspace provenance must not transfer to a different helper")
		})
	}
}

func newResetWorkspaceManager(t *testing.T, repo *sqliterepo.Repository, session *models.TaskSession) *lifecycle.Manager {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	address := server.Listener.Addr().(*net.TCPAddr)
	backend := &resetWorkspaceBackend{address: address}
	log := testLogger()
	registry := lifecycle.NewExecutorRegistry(log)
	registry.Register(backend)
	mgr := lifecycle.NewManager(nil, nil, registry, nil, nil, nil, lifecycle.ExecutorFallbackDeny, t.TempDir(), log)
	mgr.SetExecutorRunningWriter(repo)
	mgr.SetWorkspaceInfoProvider(resetWorkspaceProvider{info: lifecycle.WorkspaceInfo{
		TaskID: session.TaskID, SessionID: session.ID, WorkspacePath: t.TempDir(),
		AgentID: "omp-acp", ExecutorType: string(models.ExecutorTypeLocal),
		DeliveryIncarnationID: session.QueueIncarnationID, DeliveryHarnessGeneration: 1,
		DeliveryStreamID: session.QueueIncarnationID + ":g1",
	}})
	t.Cleanup(func() { require.NoError(t, mgr.Stop()) })
	require.NoError(t, mgr.Start(t.Context()))
	return mgr
}

type resetWorkspaceProvider struct {
	lifecycle.WorkspaceInfoProvider
	info lifecycle.WorkspaceInfo
}

func (p resetWorkspaceProvider) GetWorkspaceInfoForSession(context.Context, string, string) (*lifecycle.WorkspaceInfo, error) {
	return &p.info, nil
}

type resetWorkspaceBackend struct {
	lifecycle.ExecutorBackend
	address *net.TCPAddr
}

func (*resetWorkspaceBackend) RecoverInstances(context.Context, []*models.ExecutorRunning) ([]*lifecycle.ExecutorInstance, error) {
	return nil, nil
}

func (*resetWorkspaceBackend) Name() executor.Name                  { return executor.NameStandalone }
func (*resetWorkspaceBackend) HealthCheck(context.Context) error    { return nil }
func (*resetWorkspaceBackend) RequiresCloneURL() bool               { return false }
func (*resetWorkspaceBackend) ShouldApplyPreferredShell() bool      { return false }
func (*resetWorkspaceBackend) IsAlwaysResumable() bool               { return false }
func (*resetWorkspaceBackend) StopInstance(context.Context, *lifecycle.ExecutorInstance, bool) error {
	return nil
}

func (b *resetWorkspaceBackend) CreateInstance(_ context.Context, req *lifecycle.ExecutorCreateRequest) (*lifecycle.ExecutorInstance, error) {
	return &lifecycle.ExecutorInstance{InstanceID: req.InstanceID, Client: agentctl.NewClient(b.address.IP.String(), b.address.Port, testLogger()),
		WorkspacePath: req.WorkspacePath}, nil
}
