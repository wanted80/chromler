package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/connhelper/commandconn"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

const serviceLabel = "com.docker.compose.service"
const ownershipConflict = "Docker state belongs to a different project or deployment directory. Check COMPOSE_PROJECT_NAME in the deployment .env."

var monitoredServices = []string{"worker", "vpn", "http-vpn"}

// Use the same context as Compose. The Docker CLI handles authentication and
// transport for remote contexts. Never silently switch to the default socket.
func openEngine(ctx context.Context) (*client.Client, error) {
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		cmd := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		host = strings.TrimSpace(string(out))
		if err != nil || host == "" {
			return nil, dockerError("Cannot resolve the current Docker context. Check docker context show.")
		}
	}
	transport := client.WithHost(host)
	if !strings.HasPrefix(host, "unix://") {
		transport = client.WithDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
			return commandconn.New(ctx, "docker", "system", "dial-stdio")
		})
	}
	cli, err := client.New(transport, client.WithAPIVersionFromEnv())
	if err != nil {
		return nil, dockerError("Invalid Docker endpoint or API version.")
	}
	return cli, nil
}

type serviceState struct {
	id           string
	name         string
	networkMode  string
	State        string       `json:"state"`
	Health       string       `json:"health,omitempty"`
	StartedAt    string       `json:"startedAt,omitempty"`
	Restarts     int          `json:"restarts"`
	OOMKilled    bool         `json:"oomKilled"`
	MemoryLimit  int64        `json:"memoryLimitBytes,omitempty"`
	SharedMemory int64        `json:"sharedMemoryBytes,omitempty"`
	Usage        *usageSample `json:"usage,omitempty"`
	mounts       map[string]bool
}

type inventory map[string]*serviceState

func (d deployment) ownProject(p project, mode ownership) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	api, err := openEngine(ctx)
	if err != nil {
		return err
	}
	defer api.Close()
	_, err = d.ownedContainers(ctx, api, p, mode)
	return err
}

// Check both directions, including stopped containers and setup jobs. The
// reservation protects retained state after Compose removes the containers.
func (d deployment) ownedContainers(ctx context.Context, api *client.Client, p project, mode ownership) ([]container.Summary, error) {
	dir, err := filepath.EvalSymlinks(d.dir)
	if err != nil {
		return nil, err
	}
	var containers []container.Summary
	for _, filter := range []string{composeProject + "=" + p.Name, composeDirectory + "=" + dir} {
		list, err := api.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", filter)})
		if err != nil {
			return nil, dockerError("Cannot list Docker containers. Check the selected context and daemon access.")
		}
		for _, c := range list.Items {
			if c.Labels[composeProject] != p.Name || c.Labels[composeDirectory] != dir {
				return nil, invalid(ownershipConflict)
			}
		}
		containers = append(containers, list.Items...)
	}
	owned, err := volumeOwner(ctx, api, p.Name, dir)
	if err != nil {
		return nil, err
	}
	if mode != checkOwner && !owned {
		if err := reserveState(ctx, api, p.Name, dir, mode, len(containers) != 0); err != nil {
			return nil, err
		}
	}
	return containers, nil
}

func volumeOwner(ctx context.Context, api *client.Client, project, dir string) (bool, error) {
	owned := false
	for _, filter := range []string{ownerProject + "=" + project, ownerDirectory + "=" + dir} {
		list, err := api.VolumeList(ctx, client.VolumeListOptions{Filters: make(client.Filters).Add("label", filter)})
		if err != nil || len(list.Warnings) > 0 {
			return false, dockerError("Cannot verify Docker volume ownership.")
		}
		for _, v := range list.Items {
			if v.Labels[ownerProject] != project || v.Labels[ownerDirectory] != dir {
				return false, invalid(ownershipConflict)
			}
			owned = true
		}
	}
	return owned, nil
}

func reserveState(ctx context.Context, api *client.Client, project, dir string, mode ownership, hasContainers bool) error {
	list, err := api.VolumeList(ctx, client.VolumeListOptions{Filters: make(client.Filters).Add("label", composeProject+"="+project)})
	if err != nil || len(list.Warnings) > 0 {
		return dockerError("Cannot check retained Compose volumes.")
	}
	if len(list.Items) > 0 && !hasContainers {
		return invalid("Retained Compose volumes have no recorded owner. Verify their project and original directory before managing this deployment.")
	}
	if mode == previewReservation || (len(list.Items) == 0 && mode == preserve) {
		return nil
	}
	// The daemon can return an existing volume with the requested name.
	name := "chromler-owner-" + project
	result, err := api.VolumeCreate(ctx, client.VolumeCreateOptions{
		Name: name, Labels: map[string]string{ownerProject: project, ownerDirectory: dir},
	})
	if err != nil {
		return dockerError("Cannot reserve Docker state for this deployment.")
	}
	// Check both directions again in case another deployment claimed the
	// same directory under a different project during creation.
	owned, err := volumeOwner(ctx, api, project, dir)
	if err != nil {
		return err
	}
	v := result.Volume
	if !owned || v.Name != name || v.Labels[ownerProject] != project || v.Labels[ownerDirectory] != dir {
		return invalid("Could not reserve Docker state for this deployment directory.")
	}
	return nil
}

func monitoredService(labels map[string]string) (string, bool) {
	name := labels[serviceLabel]
	return name, slices.Contains(monitoredServices, name) && !strings.EqualFold(labels["com.docker.compose.oneoff"], "true")
}

func inspectServices(ctx context.Context, api *client.Client, containers []container.Summary) (inventory, error) {
	items := inventory{}
	for _, c := range containers {
		name, ok := monitoredService(c.Labels)
		if !ok {
			continue
		}
		if old := items[name]; old != nil && old.id != c.ID {
			return nil, dockerError("Multiple containers found for %s. Check whether Compose is recreating services.", name)
		}
		items[name] = &serviceState{id: c.ID}
	}
	for name, item := range items {
		resp, err := api.ContainerInspect(ctx, item.id, client.ContainerInspectOptions{})
		c := resp.Container
		if err != nil || c.State == nil || c.ID != item.id {
			return nil, dockerError("Cannot inspect %s. Check whether Compose is recreating services.", name)
		}
		item.State = string(c.State.Status)
		item.name = strings.TrimPrefix(c.Name, "/")
		item.StartedAt = c.State.StartedAt
		item.Restarts = c.RestartCount
		item.OOMKilled = c.State.OOMKilled
		if c.State.Health != nil {
			item.Health = string(c.State.Health.Status)
		}
		if c.HostConfig != nil {
			item.networkMode = string(c.HostConfig.NetworkMode)
			item.MemoryLimit = c.HostConfig.Memory
			item.SharedMemory = c.HostConfig.ShmSize
		}
		item.mounts = make(map[string]bool)
		for _, m := range c.Mounts {
			item.mounts[m.Destination] = m.RW
		}
	}
	return items, nil
}

func (i inventory) running(name string) bool {
	return i[name] != nil && i[name].State == "running"
}

func (i inventory) sharesBrowserVPN() bool {
	vpn := i["vpn"]
	target, ok := strings.CutPrefix(i["worker"].networkMode, "container:")
	return ok && vpn != nil && target != "" && (target == vpn.id || strings.TrimPrefix(target, "/") == vpn.name)
}

func (d deployment) resources(parent context.Context, api *client.Client, p project, previous inventory) (inventory, error) {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	containers, err := d.ownedContainers(ctx, api, p, checkOwner)
	if err != nil {
		return nil, err
	}
	items, err := inspectServices(ctx, api, containers)
	if err == nil {
		items.sample(ctx, api, previous)
	}
	return items, err
}

func (d deployment) events(ctx context.Context, api *client.Client, p project, since string) error {
	dir, err := filepath.EvalSymlinks(d.dir)
	if err != nil {
		return err
	}
	filters := make(client.Filters).Add("type", "container").Add("label", composeProject+"="+p.Name)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := api.Events(ctx, client.EventsListOptions{Since: since, Filters: filters})
	for {
		select {
		case err := <-stream.Err:
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return dockerError("Docker event stream unavailable. Check the selected context.")
		case event := <-stream.Messages:
			labels := event.Actor.Attributes
			name, ok := monitoredService(labels)
			if !ok || labels[composeProject] != p.Name || labels[composeDirectory] != dir {
				continue
			}
			// Never print command events, health-check output or arbitrary labels.
			switch event.Action {
			case events.ActionCreate, events.ActionStart, events.ActionRestart, events.ActionStop, events.ActionDie, events.ActionOOM, events.ActionDestroy,
				events.ActionPause, events.ActionUnPause, events.ActionHealthStatusHealthy, events.ActionHealthStatusUnhealthy, events.ActionHealthStatusRunning:
				if _, err := fmt.Printf("%s  %-8s  %s\n", time.Unix(event.Time, 0).UTC().Format(time.RFC3339), name, event.Action); err != nil {
					cancel()
					<-stream.Err
					return err
				}
			}
		}
	}
}

type usageSample struct {
	CPU                 *float64 `json:"cpuPercent"`
	Memory              uint64   `json:"memoryBytes"`
	Limit               uint64   `json:"limitBytes"`
	PIDs                uint64   `json:"pids"`
	Received            uint64   `json:"receivedBytes"`
	Sent                uint64   `json:"sentBytes"`
	totalCPU, systemCPU uint64
}

func usageOf(s container.StatsResponse) *usageSample {
	v := &usageSample{Memory: s.MemoryStats.Usage, Limit: s.MemoryStats.Limit, PIDs: s.PidsStats.Current}
	cur, prev := s.CPUStats, s.PreCPUStats
	v.totalCPU, v.systemCPU = cur.CPUUsage.TotalUsage, cur.SystemUsage
	if prev.SystemUsage > 0 && cur.SystemUsage > prev.SystemUsage && cur.OnlineCPUs > 0 && cur.CPUUsage.TotalUsage >= prev.CPUUsage.TotalUsage {
		percent := 100 * float64(cur.OnlineCPUs) * float64(cur.CPUUsage.TotalUsage-prev.CPUUsage.TotalUsage) / float64(cur.SystemUsage-prev.SystemUsage)
		v.CPU = &percent
	}
	// Match Docker's Linux working set on both cgroup versions.
	cache, ok := s.MemoryStats.Stats["total_inactive_file"]
	if !ok {
		cache = s.MemoryStats.Stats["inactive_file"]
	}
	if cache < v.Memory {
		v.Memory -= cache
	}
	for _, n := range s.Networks {
		v.Received += n.RxBytes
		v.Sent += n.TxBytes
	}
	return v
}

// Collect the first pair concurrently. Subsequent dashboard refreshes can
// measure CPU over the interval since the last successful read.
func (i inventory) sample(ctx context.Context, api *client.Client, previous inventory) {
	var group sync.WaitGroup
	for name, item := range i {
		if !i.running(name) {
			continue
		}
		group.Go(func() {
			item.sample(ctx, api, true, previous[name])
		})
	}
	group.Wait()
}

func (item *serviceState) sample(ctx context.Context, api *client.Client, cpu bool, previous *serviceState) {
	reuse := cpu && previous != nil && previous.id == item.id && item.StartedAt != "" &&
		previous.StartedAt == item.StartedAt && previous.Restarts == item.Restarts &&
		previous.Usage != nil && previous.Usage.systemCPU != 0
	stats, err := api.ContainerStats(ctx, item.id, client.ContainerStatsOptions{IncludePreviousSample: cpu && !reuse})
	if err != nil {
		return
	}
	defer stats.Body.Close()
	var data container.StatsResponse
	if json.NewDecoder(io.LimitReader(stats.Body, 2<<20)).Decode(&data) == nil && !data.Read.IsZero() {
		if reuse {
			data.PreCPUStats.CPUUsage.TotalUsage = previous.Usage.totalCPU
			data.PreCPUStats.SystemUsage = previous.Usage.systemCPU
		}
		item.Usage = usageOf(data)
	}
}

func (i inventory) rows(p theme, width int, stats bool) []string {
	rows := []string{p.rule("Docker services", width)}
	for _, name := range monitoredServices {
		item := i[name]
		if item == nil {
			continue
		}
		detail := text(item.State)
		if item.Health != "" {
			detail += " · " + text(item.Health)
		}
		if item.Restarts != 0 {
			detail += fmt.Sprintf(" · %d restarts", item.Restarts)
		}
		if item.OOMKilled {
			detail += " · OOM killed"
		}
		rows = append(rows, fit(p.key.Render(name), detail, width)...)
		if !stats || !i.running(name) {
			continue
		}
		v := item.Usage
		if v == nil {
			rows = append(rows, p.warning.Render("  Statistics unavailable"))
			continue
		}
		cpu := "—"
		if v.CPU != nil {
			cpu = fmt.Sprintf("%.1f%%", *v.CPU)
		}
		rows = append(rows, fmt.Sprintf("  CPU %s    RAM %.1f / %.1f MiB    PIDs %d", cpu, float64(v.Memory)/(1<<20), float64(v.Limit)/(1<<20), v.PIDs),
			p.muted.Render(fmt.Sprintf("  Network    ↓ %.1f MiB    ↑ %.1f MiB", float64(v.Received)/(1<<20), float64(v.Sent)/(1<<20))))
	}
	if len(i) == 0 {
		rows = append(rows, "No service containers found.")
	}
	return rows
}
