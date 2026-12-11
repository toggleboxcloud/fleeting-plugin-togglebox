package togglebox

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/crypto/ssh"
)

type fakeVM struct {
	ID          int      `json:"ID"`
	Name        string   `json:"NAME"`
	State       int      `json:"STATE"`
	LCMState    int      `json:"LCM_STATE"`
	ExternalRef string   `json:"external_ref"`
	STime       int      `json:"STIME"`
	IPs         []string `json:"ips"`
}

// fakeAPI is the User API contract the plugin relies on: service 10, creates
// complete on the first poll, destroy enforces name and expected_external_ref.
type fakeAPI struct {
	mu         sync.Mutex
	vms        map[int]*fakeVM
	nextID     int
	ops        map[string]int // idempotency key -> vm id
	failCreate int            // refuse this many creates
	power      []string       // power actions received
	lastCreate map[string]any
	throttle   bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	reply := func(v map[string]any) {
		if _, ok := v["status"]; !ok {
			v["status"] = true
		}
		json.NewEncoder(w).Encode(v)
	}
	refuse := func(code string) { reply(map[string]any{"status": false, "error_code": code, "error": []string{code}}) }

	if f.throttle {
		w.WriteHeader(http.StatusTooManyRequests)
		refuse("rate_limited")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/service/10")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == "GET" && path == "/vms":
		list := []*fakeVM{}
		for _, vm := range f.vms {
			if vm.ExternalRef == r.URL.Query().Get("external_ref") {
				list = append(list, vm)
			}
		}
		reply(map[string]any{"vms": list})
	case r.Method == "POST" && path == "/vms":
		key := body["idempotency_key"].(string)
		if _, replay := f.ops[key]; !replay {
			if f.failCreate > 0 {
				f.failCreate--
				refuse("quota_exceeded")
				return
			}
			f.nextID++
			f.lastCreate = body
			f.vms[f.nextID] = &fakeVM{ID: f.nextID, Name: "acct-" + body["hostname"].(string), State: 3, LCMState: 3,
				ExternalRef: body["external_ref"].(string), IPs: []string{"10.0.0.5", "203.0.113.5"}}
			f.ops[key] = f.nextID
		}
		reply(map[string]any{"operation": "vm_create", "operation_id": "vmprov_" + key})
	case r.Method == "GET" && path == "/operation-status":
		id := f.ops[strings.TrimPrefix(r.URL.Query().Get("operation_id"), "vmprov_")]
		reply(map[string]any{"operation_status": "completed", "destination_vmid": id})
	case r.Method == "GET" && len(parts) == 2 && parts[0] == "vm":
		id, _ := strconv.Atoi(parts[1])
		if vm, ok := f.vms[id]; ok {
			reply(map[string]any{"vm": vm})
			return
		}
		refuse("not_owned")
	case r.Method == "POST" && len(parts) == 3 && (parts[2] == "shutdown" || parts[2] == "poweron"):
		id, _ := strconv.Atoi(parts[1])
		f.power = append(f.power, parts[2]+" "+parts[1])
		f.vms[id].State, f.vms[id].LCMState = 8, 0
		if parts[2] == "poweron" {
			f.vms[id].State, f.vms[id].LCMState = 3, 3
		}
		reply(map[string]any{"operation": "vm_" + parts[2], "operation_id": "vmprov_p"})
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "destroy":
		id, _ := strconv.Atoi(parts[1])
		vm, ok := f.vms[id]
		switch {
		case !ok:
			refuse("not_owned")
		case body["name"] != vm.Name:
			refuse("invalid_input")
		case body["expected_external_ref"] != vm.ExternalRef:
			refuse("owner_mismatch")
		default:
			delete(f.vms, id)
			reply(map[string]any{"operation": "vm_destroy", "operation_id": "vmprov_d"})
		}
	default:
		http.NotFound(w, r)
	}
}

func testKey(t *testing.T) []byte {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

func newGroup(t *testing.T, api *fakeAPI) *InstanceGroup {
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	tpl := 340
	g := &InstanceGroup{Name: "ci", URL: srv.URL, Token: "tbpat_test", ServiceID: 10, TemplateID: &tpl, CPU: 2, Memory: 4,
		pollInterval: time.Millisecond}
	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		UseStaticCredentials: true, Key: testKey(t)}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func states(t *testing.T, g *InstanceGroup) map[string]provider.State {
	got := map[string]provider.State{}
	if err := g.Update(context.Background(), func(id string, s provider.State) { got[id] = s }); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestLifecycleNeverTouchesForeignVMs(t *testing.T) {
	foreign := &fakeVM{ID: 1, Name: "acct-db", State: 3, LCMState: 3, ExternalRef: "", IPs: []string{"203.0.113.9"}}
	other := &fakeVM{ID: 2, Name: "acct-other", State: 3, LCMState: 3, ExternalRef: "fleeting:other"}
	api := &fakeAPI{vms: map[int]*fakeVM{1: foreign, 2: other}, nextID: 2, ops: map[string]int{}}
	g := newGroup(t, api)
	ctx := context.Background()

	if n, err := g.Increase(ctx, 2); n != 2 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if got := states(t, g); len(got) != 2 || got["3"] != provider.StateRunning || got["4"] != provider.StateRunning {
		t.Fatalf("Update = %v", got)
	}

	// A restarted manager has no memory; the fleet comes back from the API alone.
	restarted := newGroup(t, api)
	if got := states(t, restarted); len(got) != 2 {
		t.Fatalf("after restart Update = %v", got)
	}

	info, err := restarted.ConnectInfo(ctx, "3")
	if err != nil || info.InternalAddr != "10.0.0.5" || info.ExternalAddr != "203.0.113.5" || info.Username != "root" {
		t.Fatalf("ConnectInfo = %+v, %v", info, err)
	}
	if _, err := restarted.ConnectInfo(ctx, "1"); err == nil {
		t.Fatal("ConnectInfo must refuse a VM outside the fleet")
	}
	if err := restarted.Heartbeat(ctx, "3"); err != nil {
		t.Fatal(err)
	}

	// Asked to delete VMs it does not own, the plugin deletes nothing of theirs.
	done, err := restarted.Decrease(ctx, []string{"1", "2", "3", "4"})
	if err != nil || len(done) != 4 {
		t.Fatalf("Decrease = %v, %v", done, err)
	}
	if len(api.vms) != 2 || api.vms[1] == nil || api.vms[2] == nil {
		t.Fatalf("foreign VMs were touched: %v", api.vms)
	}
	if got := states(t, restarted); len(got) != 0 {
		t.Fatalf("after Decrease Update = %v", got)
	}
}

func TestIncreaseReportsPartialSuccess(t *testing.T) {
	api := &fakeAPI{vms: map[int]*fakeVM{}, ops: map[string]int{}, failCreate: 1}
	g := newGroup(t, api)
	n, err := g.Increase(context.Background(), 3)
	if n != 2 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
}

func TestStateMapping(t *testing.T) {
	api := &fakeAPI{ops: map[string]int{}, vms: map[int]*fakeVM{
		1: {ID: 1, State: 1, ExternalRef: "fleeting:ci"},               // PENDING
		2: {ID: 2, State: 3, LCMState: 2, ExternalRef: "fleeting:ci"},  // BOOT
		3: {ID: 3, State: 3, LCMState: 3, ExternalRef: "fleeting:ci"},  // RUNNING
		4: {ID: 4, State: 3, LCMState: 12, ExternalRef: "fleeting:ci"}, // SHUTDOWN
		5: {ID: 5, State: 8, ExternalRef: "fleeting:ci"},               // POWEROFF
	}}
	g := newGroup(t, api)
	want := map[string]provider.State{"1": provider.StateCreating, "2": provider.StateCreating, "3": provider.StateRunning,
		"4": provider.StateDeleting, "5": provider.StateSuspended}
	if got := states(t, g); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if err := g.Heartbeat(context.Background(), "5"); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("a powered-off instance must be unhealthy, got %v", err)
	}
	if err := g.Heartbeat(context.Background(), "99"); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("a vanished instance must be unhealthy, got %v", err)
	}
	// A VM that never boots stops counting as creating.
	api.vms[1].STime = int(time.Now().Add(-time.Hour).Unix())
	if got := states(t, g); got["1"] != provider.StateRunning {
		t.Fatalf("stuck instance reported %v", got["1"])
	}
	// A refused read (throttling, auth) must not condemn a healthy instance.
	api.throttle = true
	if err := g.Heartbeat(context.Background(), "3"); err == nil || errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("throttled Heartbeat = %v", err)
	}
}

func TestInitRequiresStaticKey(t *testing.T) {
	tpl := 1
	g := &InstanceGroup{Name: "ci", Token: "t", ServiceID: 10, TemplateID: &tpl, CPU: 1, Memory: 1}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err == nil {
		t.Fatal("Init must refuse generated credentials")
	}
}

func TestSuspendResumeAndBootContext(t *testing.T) {
	foreign := &fakeVM{ID: 1, Name: "acct-db", State: 3, LCMState: 3}
	api := &fakeAPI{vms: map[int]*fakeVM{1: foreign}, nextID: 1, ops: map[string]int{}}
	g := newGroup(t, api)
	g.BootContext = map[string]string{"START_SCRIPT_BASE64": "dHJ1ZQ=="}
	ctx := context.Background()
	if n, err := g.Increase(ctx, 1); n != 1 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	if fmt.Sprint(api.lastCreate["boot_context"]) != "map[START_SCRIPT_BASE64:dHJ1ZQ==]" {
		t.Fatalf("boot_context not sent: %v", api.lastCreate)
	}

	// The foreign VM is refused; ours is shut down once, and not again.
	done, err := g.Suspend(ctx, []string{"1", "2"})
	if len(done) != 1 || done[0] != "2" || err == nil {
		t.Fatalf("Suspend = %v, %v", done, err)
	}
	if got := states(t, g); got["2"] != provider.StateSuspended {
		t.Fatalf("Update = %v", got)
	}
	if done, err := g.Suspend(ctx, []string{"2"}); len(done) != 1 || err != nil {
		t.Fatalf("repeat Suspend = %v, %v", done, err)
	}
	if done, err := g.Resume(ctx, []string{"2"}); len(done) != 1 || err != nil {
		t.Fatalf("Resume = %v, %v", done, err)
	}
	if got := states(t, g); got["2"] != provider.StateRunning {
		t.Fatalf("Update = %v", got)
	}
	if fmt.Sprint(api.power) != "[shutdown 2 poweron 2]" {
		t.Fatalf("power calls = %v", api.power)
	}
}
