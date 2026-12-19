package tnsapi

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// TrueNAS 27 rejects tns-csi:* user properties in pool.snapshot.clone (#389). CloneSnapshot
// must then clone without them and set them with pool.dataset.update, removing the clone if
// that fails, and leave the single-call path alone on versions that accept them.
func TestCloneSnapshotUserPropertyFallback(t *testing.T) {
	invalidProp := &Error{Code: -32001, Message: "Method call error", Data: &ErrorData{
		Error: 22, ErrorName: "EINVAL", Reason: "tns-csi:capacity_bytes: not a valid ZFS property.",
	}}
	updateFailed := &Error{Code: -32001, Message: "Method call error", Data: &ErrorData{ErrorName: "EFAULT", Reason: "update failed"}}

	tests := []struct {
		updateErr   *Error
		name        string
		wantCalls   []string
		rejectProps bool
		cloneFalse  bool // clone call returns false instead of true
		deleteFails bool
		wantErr     bool
	}{
		{name: "properties accepted", wantCalls: []string{"clone+props", "query"}},
		{name: "properties rejected", rejectProps: true, wantCalls: []string{"clone+props", "clone", "update", "query"}},
		{
			name: "properties rejected and update fails", rejectProps: true, updateErr: updateFailed, wantErr: true,
			wantCalls: []string{"clone+props", "clone", "update", "delete", "query"},
		},
		{
			name: "update and cleanup both fail", rejectProps: true, updateErr: updateFailed, deleteFails: true, wantErr: true,
			wantCalls: []string{"clone+props", "clone", "update", "delete"},
		},
		{name: "clone returns false", cloneFalse: true, wantErr: true, wantCalls: []string{"clone+props"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newMockWSServer()
			defer server.Close()

			var (
				mu    sync.Mutex
				calls []string
			)
			record := func(c string) { mu.Lock(); calls = append(calls, c); mu.Unlock() }

			server.handler = func(conn *websocket.Conn) {
				ctx := context.Background()
				for {
					_, message, err := conn.Read(ctx)
					if err != nil {
						return
					}
					var req Request
					if json.Unmarshal(message, &req) != nil {
						continue
					}
					resp := Response{ID: req.ID, Result: json.RawMessage(`true`)}
					switch req.Method {
					case "pool.snapshot.clone":
						if strings.Contains(string(message), "dataset_properties") {
							record("clone+props")
							if tt.rejectProps {
								resp.Result, resp.Error = nil, invalidProp
							} else if tt.cloneFalse {
								resp.Result = json.RawMessage(`false`)
							}
						} else {
							record("clone")
						}
					case "pool.dataset.update":
						record("update")
						if !strings.Contains(string(message), `"key":"tns-csi:managed_by","value":"tns-csi"`) {
							t.Errorf("pool.dataset.update did not carry managed_by: %s", message)
						}
						if tt.updateErr != nil {
							resp.Result, resp.Error = nil, tt.updateErr
						} else {
							resp.Result = json.RawMessage(`{"id": "tank/csi/pvc-clone"}`)
						}
					case "pool.dataset.delete":
						record("delete")
						if tt.deleteFails {
							resp.Result, resp.Error = nil, updateFailed
						}
					case "pool.dataset.query":
						record("query")
						// After a delete, report the dataset gone so DeleteDataset's verification passes.
						mu.Lock()
						deleted := len(calls) > 1 && calls[len(calls)-2] == "delete"
						mu.Unlock()
						if deleted {
							resp.Result = json.RawMessage(`[]`)
						} else {
							resp.Result = json.RawMessage(`[{"id": "tank/csi/pvc-clone", "name": "tank/csi/pvc-clone"}]`)
						}
					}
					respBytes, err := json.Marshal(resp)
					if err != nil || conn.Write(ctx, websocket.MessageText, respBytes) != nil {
						return
					}
				}
			}

			client, err := NewClient(server.URL(), "test-api-key", false)
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			defer cleanupClient(client)

			_, err = client.CloneSnapshot(context.Background(), CloneSnapshotParams{
				Snapshot:          "tank/csi/src@snap",
				Dataset:           "tank/csi/pvc-clone",
				DatasetProperties: OwnershipPropertiesV1("pvc-clone", ProtocolISCSI, DeleteStrategyDelete, "", 1<<30),
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("CloneSnapshot() error = %v, wantErr %v", err, tt.wantErr)
			}

			mu.Lock()
			defer mu.Unlock()
			if strings.Join(calls, ",") != strings.Join(tt.wantCalls, ",") {
				t.Errorf("calls = %v, want %v", calls, tt.wantCalls)
			}
		})
	}
}

// TrueNAS 27 words "not a clone" differently (#389); PromoteDataset must still return it so
// callers can treat it as nothing to promote.
func TestPromoteDatasetNotACloneTrueNAS27(t *testing.T) {
	server := newMockWSServer()
	defer server.Close()
	server.handler = func(conn *websocket.Conn) {
		ctx := context.Background()
		for {
			_, message, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var req Request
			if json.Unmarshal(message, &req) != nil {
				continue
			}
			resp := Response{ID: req.ID, Result: json.RawMessage(`true`)}
			if req.Method == "pool.dataset.promote" {
				resp.Result, resp.Error = nil, &Error{Code: -32001, Message: "Method call error", Data: &ErrorData{
					ErrorName: "EINVAL", Reason: "zfs.resource.promote: 'tank/x' is not a clone and cannot be promoted",
				}}
			}
			respBytes, err := json.Marshal(resp)
			if err != nil || conn.Write(ctx, websocket.MessageText, respBytes) != nil {
				return
			}
		}
	}
	client, err := NewClient(server.URL(), "test-api-key", false)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer cleanupClient(client)

	err = client.PromoteDataset(context.Background(), "tank/x")
	if !IsNotAClone(err) {
		t.Fatalf("PromoteDataset() error = %v, want a not-a-clone error", err)
	}
}
