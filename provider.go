// Package togglebox is a GitLab Runner Fleeting plugin that manages ToggleBox
// Cloud VPS VMs through the ToggleBox User API.
package togglebox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	tbx "github.com/toggleboxcloud/togglebox-go"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/crypto/ssh"
)

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

// InstanceGroup is one fleet: every VM in ServiceID whose external_ref is
// "fleeting:<Name>". Ownership lives on the VM, so the plugin keeps no state
// file and a restarted runner manager finds its fleet again through Update.
type InstanceGroup struct {
	Name       string `json:"name"`
	URL        string `json:"url"`
	Token      string `json:"token"`
	ServiceID  int    `json:"service_id"`
	TemplateID *int   `json:"template_id"`
	CPU        int    `json:"cpu"`
	Memory     int    `json:"memory"` // GB
	Disk       int    `json:"disk"`   // GB, optional
	NetworkIDs []int  `json:"network_ids"`
	// BootContext is passed to every create, e.g. START_SCRIPT_BASE64.
	BootContext map[string]string `json:"boot_context"`

	log          hclog.Logger
	settings     provider.Settings
	client       *tbx.Client
	sshKey       string // public key injected into every VM
	pollInterval time.Duration
}

// The name becomes part of a hostname and of external_ref.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

func (g *InstanceGroup) ref() string { return "fleeting:" + g.Name }

func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	if g.Token == "" {
		g.Token = os.Getenv("TOGGLEBOX_API_TOKEN")
	}
	switch {
	case !nameRE.MatchString(g.Name):
		return provider.ProviderInfo{}, errors.New("name must be 1-40 lowercase letters, digits or hyphens")
	case g.Token == "":
		return provider.ProviderInfo{}, errors.New("token (or TOGGLEBOX_API_TOKEN) is required")
	case g.ServiceID <= 0:
		return provider.ProviderInfo{}, errors.New("service_id is required")
	case g.TemplateID == nil:
		return provider.ProviderInfo{}, errors.New("template_id is required")
	case g.CPU <= 0 || g.Memory <= 0:
		return provider.ProviderInfo{}, errors.New("cpu and memory (GB) are required")
	}

	if settings.Protocol == "" {
		settings.Protocol = provider.ProtocolSSH
	}
	if settings.Protocol != provider.ProtocolSSH {
		return provider.ProviderInfo{}, errors.New("only the ssh protocol is supported")
	}
	// A key generated here would not match workers that outlive a manager
	// restart, so the key must come from the runner configuration.
	if !settings.UseStaticCredentials || len(settings.Key) == 0 {
		return provider.ProviderInfo{}, errors.New("connector_config needs use_static_credentials = true and key_path")
	}
	signer, err := ssh.ParsePrivateKey(settings.Key)
	if err != nil {
		return provider.ProviderInfo{}, fmt.Errorf("reading connector_config key: %w", err)
	}
	g.sshKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	if settings.Username == "" {
		settings.Username = "root"
	}
	if settings.OS == "" {
		settings.OS = "linux"
	}
	if settings.Arch == "" {
		settings.Arch = "amd64"
	}

	g.log = log
	g.settings = settings
	g.client = &tbx.Client{BaseURL: g.URL, Token: g.Token}
	if g.pollInterval == 0 {
		g.pollInterval = 5 * time.Second
	}

	// Fail now on a bad token, service or URL instead of on the first job.
	if _, err := g.client.ListVMsByRef(ctx, g.ServiceID, g.ref()); err != nil {
		return provider.ProviderInfo{}, err
	}
	return provider.ProviderInfo{
		ID:           fmt.Sprintf("togglebox/%d/%s", g.ServiceID, g.Name),
		MaxSize:      1000, // the runner's max_instances and the service quota are the real limits
		Capabilities: []provider.Capability{provider.CapabilitySuspendResume},
	}, nil
}

func (g *InstanceGroup) Update(ctx context.Context, fn func(instance string, state provider.State)) error {
	vms, err := g.client.ListVMsByRef(ctx, g.ServiceID, g.ref())
	if err != nil {
		return err
	}
	// VMs that are gone are simply not reported; fleeting prunes them.
	for _, vm := range vms {
		fn(strconv.Itoa(int(vm.ID)), state(vm))
	}
	return nil
}

// A VM still not booted after this long is stuck (no capacity, held).
const createDeadline = 15 * time.Minute

// state maps an OpenNebula state. Deleting comes only from the VM itself: an
// accepted destroy that has no effect must keep reading as running, because
// that is what makes fleeting retry the Decrease.
func state(vm tbx.VM) provider.State {
	switch lcm := int(vm.LCMState); {
	case vm.State == tbx.StateActive && (lcm == 11 || lcm == 12 || lcm == 23): // EPILOG, SHUTDOWN, CLEANUP_DELETE
		return provider.StateDeleting
	case vm.State == 0, vm.State == tbx.StatePending, vm.State == tbx.StateHold, vm.State == tbx.StateCloning,
		vm.State == tbx.StateActive && lcm <= 2: // LCM_INIT, PROLOG, BOOT
		if vm.STime > 0 && time.Since(time.Unix(int64(vm.STime), 0)) > createDeadline {
			break // stuck: fall through to running, so the runner removes it
		}
		return provider.StateCreating
	// Suspend is a power-off: the disk, and Docker's image cache on it, survive.
	case vm.State == tbx.StatePoweroff:
		return provider.StateSuspended
	case vm.State == tbx.StateActive && lcm == tbx.LCMShutdownPoweroff:
		return provider.StateSuspending
	case vm.State == tbx.StateActive && lcm == tbx.LCMBootPoweroff:
		return provider.StateResuming
	}
	// Stuck, stopped and failed VMs are reported running on purpose: the runner
	// then fails to connect or Heartbeat fails, and it removes the instance.
	// Reported as creating, they would be billed forever.
	return provider.StateRunning
}

func (g *InstanceGroup) Increase(ctx context.Context, n int) (int, error) {
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		succeeded int
		errs      []error
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := g.create(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			succeeded++
		}()
	}
	wg.Wait()
	err := errors.Join(errs...)
	if succeeded > 0 && err != nil {
		g.log.Error("partially increased fleet", "err", err)
		err = nil
	}
	return succeeded, err
}

func (g *InstanceGroup) create(ctx context.Context) error {
	suffix := make([]byte, 8)
	rand.Read(suffix)
	hostname := g.Name + "-" + hex.EncodeToString(suffix)
	req := tbx.CreateVMRequest{
		TemplateID:      *g.TemplateID,
		Hostname:        hostname,
		CPU:             g.CPU,
		Memory:          g.Memory,
		PrimaryDiskSize: g.Disk,
		NetworkIDs:      g.NetworkIDs,
		SSHKey:          g.sshKey,
		ExternalRef:     g.ref(),
		BootContext:     g.BootContext,
		IdempotencyKey:  "fleeting:" + hostname,
	}
	op, err := g.client.CreateVM(ctx, g.ServiceID, req)
	var refused *tbx.Error
	if err != nil && !errors.As(err, &refused) {
		// Lost response: the same idempotency key returns the same operation.
		op, err = g.client.CreateVM(ctx, g.ServiceID, req)
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", hostname, err)
	}
	// Wait for the result: fleeting never expires an accepted request, so a
	// create counted here that later failed would hold a slot forever. The
	// provisioner loop is blocked meanwhile, hence the short cap. If the wait
	// is cut short the VM is not lost: it carries external_ref, so the next
	// Update reports it.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	st, err := g.client.WaitOperation(ctx, g.ServiceID, op, g.pollInterval)
	if err != nil {
		return fmt.Errorf("create %s: %w", hostname, err)
	}
	g.log.Info("created instance", "id", int(st.DestinationVMID), "hostname", hostname)
	return nil
}

func (g *InstanceGroup) Decrease(ctx context.Context, instances []string) ([]string, error) {
	if len(instances) == 0 {
		return nil, nil
	}
	vms, err := g.client.ListVMsByRef(ctx, g.ServiceID, g.ref())
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, vm := range vms {
		names[strconv.Itoa(int(vm.ID))] = vm.Name
	}
	var (
		succeeded []string
		errs      []error
	)
	for _, id := range instances {
		name, ok := names[id]
		if !ok {
			succeeded = append(succeeded, id) // already gone, or never ours: nothing to delete
			continue
		}
		vmID, _ := strconv.Atoi(id)
		// expected_external_ref makes the API refuse a VM this fleet does not own.
		if _, err := g.client.DestroyVM(ctx, g.ServiceID, vmID, name, g.ref(), "fleeting:destroy:"+id); err != nil {
			errs = append(errs, fmt.Errorf("destroy %s: %w", id, err))
			continue
		}
		succeeded = append(succeeded, id)
	}
	err = errors.Join(errs...)
	if len(succeeded) > 0 && err != nil {
		g.log.Error("partially decreased fleet", "err", err)
		err = nil
	}
	return succeeded, err
}

// vm reads one instance and refuses any VM outside this fleet.
func (g *InstanceGroup) vm(ctx context.Context, instance string) (tbx.VM, error) {
	id, err := strconv.Atoi(instance)
	if err != nil {
		return tbx.VM{}, fmt.Errorf("invalid instance id %q", instance)
	}
	vm, err := g.client.GetVM(ctx, g.ServiceID, id)
	if err != nil {
		return tbx.VM{}, err
	}
	if vm.ExternalRef != g.ref() {
		return tbx.VM{}, fmt.Errorf("instance %s does not belong to %s", instance, g.ref())
	}
	return vm, nil
}

func (g *InstanceGroup) ConnectInfo(ctx context.Context, instance string) (provider.ConnectInfo, error) {
	vm, err := g.vm(ctx, instance)
	if err != nil {
		return provider.ConnectInfo{}, err
	}
	info := provider.ConnectInfo{ConnectorConfig: g.settings.ConnectorConfig, ID: instance}
	// The API does not label addresses, so classify IPv4 by range.
	for _, s := range vm.IPs {
		ip := net.ParseIP(s)
		if ip == nil || ip.To4() == nil {
			continue
		}
		if ip.IsPrivate() {
			if info.InternalAddr == "" {
				info.InternalAddr = s
			}
		} else if info.ExternalAddr == "" {
			info.ExternalAddr = s
		}
	}
	if info.InternalAddr == "" {
		info.InternalAddr = info.ExternalAddr // public-only VM: works without use_external_addr
	}
	if info.InternalAddr == "" {
		return provider.ConnectInfo{}, fmt.Errorf("instance %s has no IPv4 address yet", instance)
	}
	return info, nil
}

func (g *InstanceGroup) Heartbeat(ctx context.Context, instance string) error {
	vm, err := g.vm(ctx, instance)
	if err != nil {
		var refused *tbx.Error
		// Only "this VM is gone" condemns the instance. A throttled read, an
		// expired token or an API outage says nothing about it.
		if errors.Is(err, tbx.ErrNotFound) || (errors.As(err, &refused) && (refused.Code == "not_owned" || refused.HTTPStatus == 404)) {
			return fmt.Errorf("%w: %v", provider.ErrInstanceUnhealthy, err)
		}
		return err
	}
	if !vm.Running() {
		return fmt.Errorf("%w: instance %s is in state %d/%d", provider.ErrInstanceUnhealthy, instance, vm.State, vm.LCMState)
	}
	return nil
}

// Suspend shuts instances down gracefully; they stay powered off until Resume.
func (g *InstanceGroup) Suspend(ctx context.Context, instances []string) ([]string, error) {
	return g.power(ctx, instances, tbx.Shutdown, func(vm tbx.VM) bool {
		return vm.State == tbx.StatePoweroff || vm.LCMState == tbx.LCMShutdownPoweroff
	})
}

func (g *InstanceGroup) Resume(ctx context.Context, instances []string) ([]string, error) {
	return g.power(ctx, instances, tbx.PowerOn, func(vm tbx.VM) bool {
		return vm.Running() || vm.LCMState == tbx.LCMBootPoweroff
	})
}

// power sends action to each instance of this fleet that is not already done.
func (g *InstanceGroup) power(ctx context.Context, instances []string, action string, done func(tbx.VM) bool) ([]string, error) {
	var (
		succeeded []string
		errs      []error
	)
	for _, id := range instances {
		vm, err := g.vm(ctx, id) // the power routes have no owner guard; this is it
		if err == nil && !done(vm) {
			_, err = g.client.PowerVM(ctx, g.ServiceID, int(vm.ID), action)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", action, id, err))
			continue
		}
		succeeded = append(succeeded, id)
	}
	return succeeded, errors.Join(errs...)
}

func (g *InstanceGroup) Shutdown(context.Context) error { return nil }
