package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/kandev/kandev/internal/agentctl/types"
)

// TeardownHTTPError retains the status without turning a bare 404 into proof
// that an instance or its producer is gone.
type TeardownHTTPError struct {
	Status int
}

func (e *TeardownHTTPError) Error() string {
	return fmt.Sprintf("guarded teardown returned HTTP %d", e.Status)
}

// ErrTeardownTargetMismatch is a definitive refusal, never proof of absence.
var ErrTeardownTargetMismatch = errors.New(types.TeardownTargetMismatch)

func (c *Client) GetTeardownInventory(ctx context.Context) (types.TeardownInventory, error) {
	var result types.TeardownInventory
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/agent/teardown", nil)
	if err != nil {
		return result, err
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return result, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return result, &TeardownHTTPError{Status: response.StatusCode}
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return result, err
	}
	if !result.GuardedDispose || result.ProducerID == "" {
		return result, errors.New("invalid authenticated teardown inventory")
	}
	return result, nil
}

func (c *Client) StopGuarded(ctx context.Context, attempt types.TeardownRequest) (types.TeardownResult, error) {
	return postTeardown(ctx, c.httpClient, c.baseURL+"/api/v1/agent/teardown/stop", attempt)
}

func (c *Client) SealGuardedStop(ctx context.Context, attempt types.TeardownRequest) (types.TeardownResult, error) {
	return postTeardown(ctx, c.httpClient, c.baseURL+"/api/v1/agent/teardown/seal", attempt)
}

func (c *ControlClient) DisposeGuarded(ctx context.Context, id string, attempt types.TeardownRequest) (types.TeardownResult, error) {
	result, err := postTeardown(ctx, c.httpClient, c.baseURL+guardedDisposePath(id), attempt)
	if err == nil {
		if result.InstanceID != id {
			return types.TeardownResult{}, errors.New("guarded disposal response named a different instance")
		}
		return result, nil
	}
	if ctx.Err() != nil {
		return types.TeardownResult{}, err
	}
	inventory, readErr := c.ListTeardownInventory(ctx)
	if readErr != nil || !inventory.GuardedDispose {
		return types.TeardownResult{}, errors.Join(err, readErr)
	}
	for _, receipt := range inventory.TeardownReceipts {
		if receipt.InstanceID == id && receipt.TeardownRequest == attempt {
			return receipt, nil
		}
	}
	return types.TeardownResult{}, err
}

func (c *ControlClient) AckDisposalReceipt(ctx context.Context, id string, attempt types.TeardownRequest) error {
	response, err := sendTeardown(ctx, c.httpClient, c.baseURL+guardedDisposePath(id)+"/ack", attempt)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNoContent {
		return &TeardownHTTPError{Status: response.StatusCode}
	}
	return nil
}

func guardedDisposePath(id string) string {
	return "/api/v1/instances/" + url.PathEscape(id) + "/dispose"
}

func postTeardown(ctx context.Context, client *http.Client, endpoint string, attempt types.TeardownRequest) (types.TeardownResult, error) {
	var result types.TeardownResult
	response, err := sendTeardown(ctx, client, endpoint, attempt)
	if err != nil {
		return result, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusConflict {
		return result, &TeardownHTTPError{Status: response.StatusCode}
	}
	var body struct {
		types.TeardownResult
		Error string `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return result, err
	}
	result = body.TeardownResult
	if response.StatusCode == http.StatusConflict && result.State != types.TeardownSealed {
		httpErr := &TeardownHTTPError{Status: response.StatusCode}
		if body.Error == types.TeardownTargetMismatch {
			return types.TeardownResult{}, errors.Join(httpErr, ErrTeardownTargetMismatch)
		}
		return types.TeardownResult{}, httpErr
	}
	if result.State == "" {
		return types.TeardownResult{}, errors.New("guarded teardown response did not identify the exact attempt")
	}
	if result.TeardownRequest != attempt {
		return types.TeardownResult{}, fmt.Errorf("%w: guarded teardown response did not identify the exact attempt", ErrTeardownTargetMismatch)
	}
	return result, nil
}

func sendTeardown(ctx context.Context, client *http.Client, endpoint string, attempt types.TeardownRequest) (*http.Response, error) {
	body, err := json.Marshal(attempt)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	return client.Do(request)
}
