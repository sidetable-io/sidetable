package gcp

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Instance is a Compute Engine VM.
type Instance struct {
	ID              string
	Project         string
	Name            string
	Zone            string
	Status          string
	MachineType     string
	VCPUs           int64 // 0 if unknown
	MemoryMB        int64 // 0 if unknown
	OS              string
	InternalIPs     []string
	ExternalIPs     []string
	Networks        []string
	DiskCount       int
	DiskTotalGB     int64
	Provisioning    string // STANDARD, SPOT
	ServiceAccounts []string
	Created         string
	LastStarted     string
	Description     string
	Labels          map[string]string
}

// Disk is a Compute Engine persistent disk.
type Disk struct {
	ID           string
	Project      string
	Name         string
	Location     string // zone or region
	Type         string
	SizeGB       int64
	Status       string
	Users        []string // attached instance names
	SourceImage  string
	Created      string
	LastAttached string
	LastDetached string
	Labels       map[string]string
}

type instanceJSON struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Description        string            `json:"description"`
	Zone               string            `json:"zone"`
	Status             string            `json:"status"`
	MachineType        string            `json:"machineType"`
	CreationTimestamp  string            `json:"creationTimestamp"`
	LastStartTimestamp string            `json:"lastStartTimestamp"`
	Labels             map[string]string `json:"labels"`
	NetworkInterfaces  []struct {
		Network       string `json:"network"`
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
	Disks []struct {
		Boot       bool     `json:"boot"`
		DiskSizeGb string   `json:"diskSizeGb"`
		Licenses   []string `json:"licenses"`
	} `json:"disks"`
	Scheduling struct {
		ProvisioningModel string `json:"provisioningModel"`
		Preemptible       bool   `json:"preemptible"`
	} `json:"scheduling"`
	ServiceAccounts []struct {
		Email string `json:"email"`
	} `json:"serviceAccounts"`
}

// ListInstances returns all VMs in a project across all zones.
func (c *Client) ListInstances(ctx context.Context, project string) ([]Instance, error) {
	var out []Instance
	u := c.endpoint("compute") + "/projects/" + url.PathEscape(project) + "/aggregated/instances"
	params := url.Values{"maxResults": {"500"}, "returnPartialSuccess": {"true"}}
	err := c.List(ctx, u, params, "", func(body json.RawMessage) (string, error) {
		var r struct {
			Items map[string]struct {
				Instances []instanceJSON `json:"instances"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "", err
		}
		for _, scope := range r.Items {
			for _, in := range scope.Instances {
				out = append(out, in.toInstance(project))
			}
		}
		return r.NextPageToken, nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

func (in instanceJSON) toInstance(project string) Instance {
	inst := Instance{
		ID:          in.ID,
		Project:     project,
		Name:        in.Name,
		Zone:        lastSegment(in.Zone),
		Status:      in.Status,
		MachineType: lastSegment(in.MachineType),
		Created:     in.CreationTimestamp,
		LastStarted: in.LastStartTimestamp,
		Description: in.Description,
		Labels:      in.Labels,
		DiskCount:   len(in.Disks),
	}
	for _, ni := range in.NetworkInterfaces {
		if ni.NetworkIP != "" {
			inst.InternalIPs = append(inst.InternalIPs, ni.NetworkIP)
		}
		if ni.Network != "" {
			inst.Networks = append(inst.Networks, lastSegment(ni.Network))
		}
		for _, ac := range ni.AccessConfigs {
			if ac.NatIP != "" {
				inst.ExternalIPs = append(inst.ExternalIPs, ac.NatIP)
			}
		}
	}
	for _, d := range in.Disks {
		inst.DiskTotalGB += parseInt(d.DiskSizeGb)
		if d.Boot && len(d.Licenses) > 0 {
			inst.OS = lastSegment(d.Licenses[0])
		}
	}
	switch {
	case in.Scheduling.ProvisioningModel != "":
		inst.Provisioning = in.Scheduling.ProvisioningModel
	case in.Scheduling.Preemptible:
		inst.Provisioning = "PREEMPTIBLE"
	default:
		inst.Provisioning = "STANDARD"
	}
	for _, sa := range in.ServiceAccounts {
		inst.ServiceAccounts = append(inst.ServiceAccounts, sa.Email)
	}
	return inst
}

type diskJSON struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Zone                string            `json:"zone"`
	Region              string            `json:"region"`
	Type                string            `json:"type"`
	SizeGb              string            `json:"sizeGb"`
	Status              string            `json:"status"`
	Users               []string          `json:"users"`
	SourceImage         string            `json:"sourceImage"`
	CreationTimestamp   string            `json:"creationTimestamp"`
	LastAttachTimestamp string            `json:"lastAttachTimestamp"`
	LastDetachTimestamp string            `json:"lastDetachTimestamp"`
	Labels              map[string]string `json:"labels"`
}

// ListDisks returns all persistent disks in a project (zonal and regional).
func (c *Client) ListDisks(ctx context.Context, project string) ([]Disk, error) {
	var out []Disk
	u := c.endpoint("compute") + "/projects/" + url.PathEscape(project) + "/aggregated/disks"
	params := url.Values{"maxResults": {"500"}, "returnPartialSuccess": {"true"}}
	err := c.List(ctx, u, params, "", func(body json.RawMessage) (string, error) {
		var r struct {
			Items map[string]struct {
				Disks []diskJSON `json:"disks"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "", err
		}
		for _, scope := range r.Items {
			for _, d := range scope.Disks {
				loc := lastSegment(d.Zone)
				if loc == "" {
					loc = lastSegment(d.Region)
				}
				disk := Disk{
					ID:           d.ID,
					Project:      project,
					Name:         d.Name,
					Location:     loc,
					Type:         lastSegment(d.Type),
					SizeGB:       parseInt(d.SizeGb),
					Status:       d.Status,
					SourceImage:  lastSegment(d.SourceImage),
					Created:      d.CreationTimestamp,
					LastAttached: d.LastAttachTimestamp,
					LastDetached: d.LastDetachTimestamp,
					Labels:       d.Labels,
				}
				for _, u := range d.Users {
					disk.Users = append(disk.Users, lastSegment(u))
				}
				out = append(out, disk)
			}
		}
		return r.NextPageToken, nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

// MachineTypes resolves machine type names to vCPU and memory, with a cache
// shared across projects (machine type specs are the same everywhere).
type MachineTypes struct {
	c     *Client
	mu    sync.Mutex
	cache map[string][2]int64 // zone/type -> vcpu, memMB
}

// NewMachineTypes returns a resolver backed by c.
func NewMachineTypes(c *Client) *MachineTypes {
	return &MachineTypes{c: c, cache: map[string][2]int64{}}
}

var customRe = regexp.MustCompile(`custom-(\d+)-(\d+)(-ext)?$`)

// Resolve returns vCPUs and memory in MB for machineType in zone, looked up
// in project. It returns zeros when the type cannot be resolved.
func (m *MachineTypes) Resolve(ctx context.Context, project, zone, machineType string) (int64, int64) {
	if machineType == "" {
		return 0, 0
	}
	if g := customRe.FindStringSubmatch(machineType); g != nil {
		cpu, _ := strconv.ParseInt(g[1], 10, 64)
		mem, _ := strconv.ParseInt(g[2], 10, 64)
		return cpu, mem
	}
	key := zone + "/" + machineType
	m.mu.Lock()
	if v, ok := m.cache[key]; ok {
		m.mu.Unlock()
		return v[0], v[1]
	}
	m.mu.Unlock()

	var r struct {
		GuestCpus int64 `json:"guestCpus"`
		MemoryMb  int64 `json:"memoryMb"`
	}
	u := m.c.endpoint("compute") + "/projects/" + url.PathEscape(project) + "/zones/" +
		url.PathEscape(zone) + "/machineTypes/" + url.PathEscape(machineType)
	if err := m.c.Get(ctx, u, nil, &r); err != nil {
		return 0, 0 // not cached: another project may be able to read it
	}
	m.mu.Lock()
	m.cache[key] = [2]int64{r.GuestCpus, r.MemoryMb}
	m.mu.Unlock()
	return r.GuestCpus, r.MemoryMb
}

func joinNonEmpty(parts []string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, ", ")
}
