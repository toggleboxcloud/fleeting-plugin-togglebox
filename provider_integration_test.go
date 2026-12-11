package togglebox

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/connector"
	"gitlab.com/gitlab-org/fleeting/fleeting/integration"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// These tests create and destroy real, billable VMs. They run only when
// TOGGLEBOX_API_TOKEN, TOGGLEBOX_SERVICE_ID and TOGGLEBOX_TEMPLATE_ID are set;
// TOGGLEBOX_URL, TOGGLEBOX_NETWORK_ID and TOGGLEBOX_SSH_USER are optional.
func liveGroup(t *testing.T, name string) *InstanceGroup {
	serviceID, _ := strconv.Atoi(os.Getenv("TOGGLEBOX_SERVICE_ID"))
	templateID, err := strconv.Atoi(os.Getenv("TOGGLEBOX_TEMPLATE_ID"))
	if os.Getenv("TOGGLEBOX_API_TOKEN") == "" || serviceID == 0 || err != nil {
		t.Skip("TOGGLEBOX_API_TOKEN, TOGGLEBOX_SERVICE_ID and TOGGLEBOX_TEMPLATE_ID not set")
	}
	g := &InstanceGroup{Name: name, URL: os.Getenv("TOGGLEBOX_URL"), Token: os.Getenv("TOGGLEBOX_API_TOKEN"),
		ServiceID: serviceID, TemplateID: &templateID, CPU: 1, Memory: 1}
	if id, err := strconv.Atoi(os.Getenv("TOGGLEBOX_NETWORK_ID")); err == nil {
		g.NetworkIDs = []int{id}
	}
	return g
}

func liveConnector(t *testing.T) provider.ConnectorConfig {
	user := os.Getenv("TOGGLEBOX_SSH_USER")
	if user == "" {
		user = "root"
	}
	return provider.ConnectorConfig{Username: user, UseStaticCredentials: true,
		Key: testKey(t), Timeout: 10 * time.Minute}
}

func TestIntegrationProvisioning(t *testing.T) {
	g := liveGroup(t, "fleeting-verify-"+strings.ToLower(rand.Text()[:16]))
	bin := integration.BuildPluginBinary(t, "cmd/fleeting-plugin-togglebox", "fleeting-plugin-togglebox")
	integration.TestProvisioning(t, bin, integration.Config{
		PluginConfig:    g,
		ConnectorConfig: liveConnector(t),
		MaxInstances:    2,
		UseExternalAddr: true,
	})
}

// A second InstanceGroup with no shared memory must find and delete the
// first one's VM: this is a runner manager restart.
func TestIntegrationRestartRecovery(t *testing.T) {
	ctx := context.Background()
	settings := provider.Settings{ConnectorConfig: liveConnector(t)}
	list := func(g *InstanceGroup) (ids []string) {
		if err := g.Update(ctx, func(id string, _ provider.State) { ids = append(ids, id) }); err != nil {
			t.Fatal(err)
		}
		return ids
	}

	name := "fleeting-verify-restart-" + strings.ToLower(rand.Text()[:16])
	before := liveGroup(t, name)
	if _, err := before.Init(ctx, hclog.Default(), settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := before.Decrease(ctx, list(before)); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	if n, err := before.Increase(ctx, 1); n != 1 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	after := liveGroup(t, name)
	if _, err := after.Init(ctx, hclog.Default(), settings); err != nil {
		t.Fatal(err)
	}
	ids := list(after)
	if len(ids) != 1 {
		t.Fatalf("restarted group sees %v, want one instance", ids)
	}
	if done, err := after.Decrease(ctx, ids); err != nil || len(done) != 1 {
		t.Fatalf("Decrease = %v, %v", done, err)
	}
	for deadline := time.Now().Add(10 * time.Minute); len(list(after)) > 0; time.Sleep(5 * time.Second) {
		if time.Now().After(deadline) {
			t.Fatal("instance still listed 10 minutes after destroy")
		}
	}
}

// A boot script runs on first boot, and its result survives suspend and resume.
func TestIntegrationSuspendResumeBootContext(t *testing.T) {
	ctx := context.Background()
	g := liveGroup(t, "fleeting-verify-suspend-"+strings.ToLower(rand.Text()[:16]))
	g.BootContext = map[string]string{
		"START_SCRIPT_BASE64": base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\ntouch /var/tmp/fleeting-boot-ok\n")),
	}
	if _, err := g.Init(ctx, hclog.Default(), provider.Settings{ConnectorConfig: liveConnector(t)}); err != nil {
		t.Fatal(err)
	}
	current := func() (id string, state provider.State) {
		if err := g.Update(ctx, func(i string, s provider.State) { id, state = i, s }); err != nil {
			t.Fatal(err)
		}
		return id, state
	}
	waitFor := func(want provider.State) {
		for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(5 * time.Second) {
			_, state := current()
			if state == want {
				return
			}
			t.Logf("state %q, waiting for %q", state, want)
			if time.Now().After(deadline) {
				t.Fatalf("instance is %q, want %q", state, want)
			}
		}
	}
	t.Cleanup(func() {
		if id, _ := current(); id != "" {
			if _, err := g.Decrease(ctx, []string{id}); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
	})

	if n, err := g.Increase(ctx, 1); n != 1 || err != nil {
		t.Fatalf("Increase = %d, %v", n, err)
	}
	waitFor(provider.StateRunning)
	id, _ := current()
	// Let the guest finish booting, or the graceful shutdown is ignored.
	checkBootScript := func() {
		info, err := g.ConnectInfo(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(10 * time.Second) {
			err = connector.Run(ctx, info, connector.ConnectorOptions{
				RunOptions:  connector.RunOptions{Command: "test -f /var/tmp/fleeting-boot-ok", Stdout: io.Discard, Stderr: io.Discard},
				DialOptions: connector.DialOptions{UseExternalAddr: true},
			})
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("boot script marker not found: %v", err)
			}
		}
	}
	checkBootScript()

	if done, err := g.Suspend(ctx, []string{id}); len(done) != 1 || err != nil {
		t.Fatalf("Suspend = %v, %v", done, err)
	}
	waitFor(provider.StateSuspended)
	if done, err := g.Resume(ctx, []string{id}); len(done) != 1 || err != nil {
		t.Fatalf("Resume = %v, %v", done, err)
	}
	waitFor(provider.StateRunning)
	checkBootScript()
}
