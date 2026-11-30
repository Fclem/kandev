package websocket

import (
	"encoding/json"

	"github.com/kandev/kandev/internal/authz"
	"github.com/kandev/kandev/internal/task/models"
	ws "github.com/kandev/kandev/pkg/websocket"
	"go.uber.org/zap"
)

type sessionRegistration struct {
	access     models.BackgroundWorkSessionAccess
	generation uint64
}

type sessionRegistrations struct {
	subscription sessionRegistration
	focus        sessionRegistration
}

type sessionRecipient struct {
	client        *Client
	registrations sessionRegistrations
}

func (c *Client) authorizeSessionRegistration(msg *ws.Message, req SessionSubscribeRequest) (models.BackgroundWorkSessionAccess, bool) {
	if authorize := c.hub.authPolicy.Subscriptions.Observation; authorize != nil {
		access, err := authorize(c.dispatchContext(), req.SessionID, req.QueueIncarnationID)
		if err == nil {
			return access, true
		}
		if req.QueueIncarnationID != "" {
			c.sendError(msg.ID, msg.Action, ws.ErrorCodeForbidden, "cannot subscribe to this session", nil)
			return models.BackgroundWorkSessionAccess{}, false
		}
	}
	return models.BackgroundWorkSessionAccess{}, c.maySubscribeSession(msg, req.SessionID)
}

// registerSessionMembershipLocked changes only one slot. Idempotent requests
// preserve its generation; unregister/register never does. Hub.mu is held.
func (c *Client) registerSessionMembershipLocked(sessionID string, access models.BackgroundWorkSessionAccess, focus bool) bool {
	pair := c.sessionRegistrations[sessionID]
	slot := &pair.subscription
	if focus {
		slot = &pair.focus
	}
	if slot.generation != 0 && slot.access == access {
		return false
	}
	c.sessionRegistrationSequence++
	*slot = sessionRegistration{access: access, generation: c.sessionRegistrationSequence}
	if c.sessionRegistrations == nil {
		c.sessionRegistrations = make(map[string]sessionRegistrations)
	}
	c.sessionRegistrations[sessionID] = pair
	return true
}

func (c *Client) storeSessionRegistrationsLocked(sessionID string, pair sessionRegistrations) {
	if pair == (sessionRegistrations{}) {
		delete(c.sessionRegistrations, sessionID)
	} else {
		c.sessionRegistrations[sessionID] = pair
	}
}

func (h *Hub) evictSessionRecipient(sessionID string, snapshot sessionRecipient) {
	client := snapshot.client
	client.sessionSendClaim.Lock()
	h.mu.Lock()
	current := client.sessionRegistrations[sessionID]
	if current.subscription == snapshot.registrations.subscription {
		removeClientFromSubscriberMap(h.sessionSubscribers, sessionID, client)
		delete(client.sessionSubscriptions, sessionID)
		current.subscription = sessionRegistration{}
	}
	if current.focus == snapshot.registrations.focus {
		removeClientFromSubscriberMap(h.sessionMode.focusByClient, sessionID, client)
		delete(client.sessionFocus, sessionID)
		current.focus = sessionRegistration{}
	}
	client.storeSessionRegistrationsLocked(sessionID, current)
	h.mu.Unlock()
	client.sessionSendClaim.Unlock()
	h.recomputeSessionMode(sessionID)
}

type observationSendAdmission struct {
	registrations sessionRegistrations
	access        models.BackgroundWorkSessionAccess
}

func (h *Hub) broadcastBackgroundWorkObservation(sessionID, incarnation string, msg *ws.Message) {
	authorize := h.authPolicy.Subscriptions.Observation
	if authorize == nil || incarnation == "" {
		return
	}
	data, err := json.Marshal(msg)
	if err != nil {
		h.logger.Error("failed to marshal background work observation", zap.Error(err))
		return
	}
	for _, recipient := range h.snapshotSessionRecipients(sessionID) {
		pair := recipient.registrations
		if pair.subscription.access.QueueIncarnationID != incarnation {
			pair.subscription = sessionRegistration{}
		}
		if pair.focus.access.QueueIncarnationID != incarnation {
			pair.focus = sessionRegistration{}
		}
		if pair == (sessionRegistrations{}) {
			continue
		}
		access, err := authorize(recipient.client.dispatchContext(), sessionID, incarnation)
		if err != nil {
			continue
		}
		if pair.subscription.access != access {
			pair.subscription = sessionRegistration{}
		}
		if pair.focus.access != access {
			pair.focus = sessionRegistration{}
		}
		if pair != (sessionRegistrations{}) {
			recipient.client.sendNotificationFrame(outboundNotification{
				data: data, action: msg.Action, sessionID: sessionID,
				observation: &observationSendAdmission{registrations: pair, access: access},
			})
		}
	}
}

// admitObservation marks a frame admitted while the exact access grant and
// socket registration are both stable. No connection I/O is allowed here.
func (c *Client) admitObservation(frame outboundNotification) bool {
	admission := frame.observation
	authorize := c.hub.authPolicy.Subscriptions.Observation
	if authorize == nil || admission == nil || admission.access.QueueIncarnationID == "" {
		return false
	}
	defer authz.ObservationAdmission(admission.access.WorkspaceID)()
	c.sessionSendClaim.Lock()
	defer c.sessionSendClaim.Unlock()
	access, err := authorize(c.dispatchContext(), frame.sessionID, admission.access.QueueIncarnationID)
	if err != nil || access != admission.access {
		return false
	}
	c.hub.mu.RLock()
	defer c.hub.mu.RUnlock()
	current := c.sessionRegistrations[frame.sessionID]
	return (admission.registrations.subscription.generation != 0 && current.subscription == admission.registrations.subscription &&
		c.hub.sessionSubscribers[frame.sessionID][c]) ||
		(admission.registrations.focus.generation != 0 && current.focus == admission.registrations.focus &&
			c.hub.sessionMode.focusByClient[frame.sessionID][c])
}
