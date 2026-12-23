package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The OMP capture container starts omp with acpdbg, not with this adapter.
// OMP chooses its bash frames from the client capabilities, so a recording
// describes Kandev's traffic only while both clients advertise the same ones.
func TestOMPCaptureAdvertisesKandevClientCapabilities(t *testing.T) {
	data, err := os.ReadFile("testdata/omp/capture/client-capabilities.json")
	if err != nil {
		t.Fatal(err)
	}
	var captured map[string]any
	if err := json.Unmarshal(data, &captured); err != nil {
		t.Fatalf("parse capture capabilities: %v", err)
	}
	wire, err := json.Marshal(clientCapabilitiesForAgent("omp-acp", false, false))
	if err != nil {
		t.Fatal(err)
	}
	var live map[string]any
	if err := json.Unmarshal(wire, &live); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(captured, live) {
		t.Fatalf("capture advertises %v, Kandev advertises %v", captured, live)
	}
}
