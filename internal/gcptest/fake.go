// Package gcptest is a fake Google Cloud API server for tests. It serves the
// handful of read-only endpoints sidetable calls, with paging and the error
// shapes the real APIs return.
package gcptest

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Project is a fake project.
type Project struct {
	ID, Name, Number, Parent string
	Labels                   map[string]string
}

// VM is a fake instance.
type VM struct {
	Name, Zone, MachineType, Status, ExternalIP string
	DiskGB                                      int64
	Labels                                      map[string]string
}

// Disk is a fake persistent disk not created from VMs (VMs get boot disks).
type Disk struct {
	Name, Zone string
	SizeGB     int64
	AttachedTo string
}

// Bucket is a fake bucket.
type Bucket struct {
	Name, Location, Class string
	Bytes                 float64
	Objects               int64
	Public                bool
	Labels                map[string]string
}

// Fixture is the fake cloud.
type Fixture struct {
	Projects        []Project
	VMs             map[string][]VM     // by project
	Disks           map[string][]Disk   // by project
	Buckets         map[string][]Bucket // by project
	ComputeDisabled map[string]bool
	Forbidden       map[string]bool // every call for these projects returns 403
	Folders         map[string]string
	PageSize        int
}

// Server is a running fake.
type Server struct {
	*httptest.Server
	mu   sync.Mutex
	fx   *Fixture
	hits map[string]int
}

// New starts a fake server for fx.
func New(fx *Fixture) *Server {
	s := &Server{fx: fx, hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Endpoints returns gcp.Client endpoint overrides for this server.
func (s *Server) Endpoints() map[string]string {
	return map[string]string{
		"crm":        s.URL + "/crm",
		"compute":    s.URL + "/compute",
		"storage":    s.URL + "/storage",
		"monitoring": s.URL + "/monitoring",
	}
}

// Methods returns how many requests used each HTTP method.
func (s *Server) Methods() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k, v := range s.hits {
		out[k] = v
	}
	return out
}

// SetFixture swaps the fake cloud, to simulate changes between runs.
func (s *Server) SetFixture(fx *Fixture) {
	s.mu.Lock()
	s.fx = fx
	s.mu.Unlock()
}

var (
	reProject   = regexp.MustCompile(`^/crm/projects/([^/:]+)$`)
	reFolder    = regexp.MustCompile(`^/crm/(folders/[^/]+)$`)
	reInstances = regexp.MustCompile(`^/compute/projects/([^/]+)/aggregated/instances$`)
	reDisks     = regexp.MustCompile(`^/compute/projects/([^/]+)/aggregated/disks$`)
	reMType     = regexp.MustCompile(`^/compute/projects/([^/]+)/zones/([^/]+)/machineTypes/([^/]+)$`)
	reBucketIAM = regexp.MustCompile(`^/storage/b/([^/]+)/iam$`)
	reSeries    = regexp.MustCompile(`^/monitoring/projects/([^/]+)/timeSeries$`)
	reStdType   = regexp.MustCompile(`^(e2|n1|n2|n2d|c2|c3|t2d)-(standard|highmem|highcpu)-(\d+)$`)
)

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hits[r.Method]++
	fx := s.fx
	s.mu.Unlock()

	if r.Method != http.MethodGet {
		apiError(w, 405, "METHOD_NOT_ALLOWED", "", "read-only fake")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		apiError(w, 401, "UNAUTHENTICATED", "", "missing token")
		return
	}
	p := r.URL.Path
	q := r.URL.Query()
	forbidden := func(project string) bool {
		if fx.Forbidden[project] {
			apiError(w, 403, "PERMISSION_DENIED", "IAM_PERMISSION_DENIED", "Permission denied on resource project "+project)
			return true
		}
		return false
	}

	switch {
	case p == "/crm/projects:search":
		var items []any
		for _, pr := range fx.Projects {
			items = append(items, projectJSON(pr))
		}
		page(w, q, fx.PageSize, "projects", items)

	case reProject.MatchString(p):
		id := reProject.FindStringSubmatch(p)[1]
		for _, pr := range fx.Projects {
			if pr.ID == id {
				writeJSON(w, projectJSON(pr))
				return
			}
		}
		apiError(w, 403, "PERMISSION_DENIED", "", "Permission denied on resource project "+id+" (or it may not exist)")

	case reFolder.MatchString(p):
		name := reFolder.FindStringSubmatch(p)[1]
		if dn, ok := fx.Folders[name]; ok {
			writeJSON(w, map[string]string{"name": name, "displayName": dn, "parent": "organizations/1"})
			return
		}
		apiError(w, 403, "PERMISSION_DENIED", "", "no access")

	case p == "/crm/organizations/1":
		writeJSON(w, map[string]string{"name": "organizations/1", "displayName": "example.org"})

	case reInstances.MatchString(p):
		proj := reInstances.FindStringSubmatch(p)[1]
		if forbidden(proj) || s.computeOff(w, fx, proj) {
			return
		}
		byZone := map[string][]any{}
		for _, vm := range fx.VMs[proj] {
			byZone["zones/"+vm.Zone] = append(byZone["zones/"+vm.Zone], instanceJSON(proj, vm))
		}
		writeAggregated(w, "instances", byZone)

	case reDisks.MatchString(p):
		proj := reDisks.FindStringSubmatch(p)[1]
		if forbidden(proj) || s.computeOff(w, fx, proj) {
			return
		}
		byZone := map[string][]any{}
		for _, vm := range fx.VMs[proj] {
			byZone["zones/"+vm.Zone] = append(byZone["zones/"+vm.Zone], map[string]any{
				"id": stableID("disk/" + proj + "/" + vm.Name), "name": vm.Name, "sizeGb": fmt.Sprint(vm.DiskGB),
				"zone":   "https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + vm.Zone,
				"type":   "https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + vm.Zone + "/diskTypes/pd-balanced",
				"status": "READY", "creationTimestamp": "2024-05-01T10:00:00.000-07:00",
				"users": []string{"https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + vm.Zone + "/instances/" + vm.Name},
			})
		}
		for _, d := range fx.Disks[proj] {
			disk := map[string]any{
				"id": stableID("disk/" + proj + "/" + d.Name), "name": d.Name, "sizeGb": fmt.Sprint(d.SizeGB),
				"zone":   "https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + d.Zone,
				"type":   "https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + d.Zone + "/diskTypes/pd-standard",
				"status": "READY", "creationTimestamp": "2023-01-15T08:00:00.000-07:00",
				"lastDetachTimestamp": "2024-02-01T08:00:00.000-07:00",
			}
			if d.AttachedTo != "" {
				disk["users"] = []string{"https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + d.Zone + "/instances/" + d.AttachedTo}
			}
			byZone["zones/"+d.Zone] = append(byZone["zones/"+d.Zone], disk)
		}
		writeAggregated(w, "disks", byZone)

	case reMType.MatchString(p):
		name := reMType.FindStringSubmatch(p)[3]
		cpu, mem := machineSpec(name)
		if cpu == 0 {
			apiError(w, 404, "NOT_FOUND", "", "machine type not found")
			return
		}
		writeJSON(w, map[string]any{"name": name, "guestCpus": cpu, "memoryMb": mem})

	case p == "/storage/b":
		proj := q.Get("project")
		if forbidden(proj) {
			return
		}
		var items []any
		for _, b := range fx.Buckets[proj] {
			items = append(items, map[string]any{
				"name": b.Name, "location": b.Location, "locationType": "region", "storageClass": b.Class,
				"timeCreated": "2024-03-10T09:30:00.000Z", "updated": "2024-03-10T09:30:00.000Z", "labels": b.Labels,
				"iamConfiguration": map[string]any{"uniformBucketLevelAccess": map[string]bool{"enabled": true},
					"publicAccessPrevention": "inherited"},
				"softDeletePolicy": map[string]string{"retentionDurationSeconds": "604800"},
			})
		}
		page(w, q, fx.PageSize, "items", items)

	case reBucketIAM.MatchString(p):
		name := reBucketIAM.FindStringSubmatch(p)[1]
		members := []string{"projectViewer:x"}
		for _, bs := range fx.Buckets {
			for _, b := range bs {
				if b.Name == name && b.Public {
					members = append(members, "allUsers")
				}
			}
		}
		writeJSON(w, map[string]any{"bindings": []any{map[string]any{"role": "roles/storage.objectViewer", "members": members}}})

	case reSeries.MatchString(p):
		proj := reSeries.FindStringSubmatch(p)[1]
		if forbidden(proj) {
			return
		}
		count := strings.Contains(q.Get("filter"), "object_count")
		var series []any
		for _, b := range fx.Buckets[proj] {
			if b.Bytes == 0 && b.Objects == 0 {
				continue // empty buckets have no series
			}
			val := map[string]any{"doubleValue": b.Bytes}
			if count {
				val = map[string]any{"int64Value": strconv.FormatInt(b.Objects, 10)}
			}
			series = append(series, map[string]any{
				"resource": map[string]any{"type": "gcs_bucket", "labels": map[string]string{"bucket_name": b.Name}},
				"points":   []any{map[string]any{"value": val}},
			})
		}
		page(w, q, fx.PageSize, "timeSeries", series)

	default:
		apiError(w, 404, "NOT_FOUND", "", "fake: no handler for "+p)
	}
}

func (s *Server) computeOff(w http.ResponseWriter, fx *Fixture, proj string) bool {
	if fx.ComputeDisabled[proj] {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(403)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"code": 403, "status": "PERMISSION_DENIED",
			"message": "Compute Engine API has not been used in project " + proj + " before or it is disabled.",
			"errors":  []any{map[string]string{"reason": "accessNotConfigured"}},
			"details": []any{map[string]string{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "SERVICE_DISABLED"}},
		}})
		return true
	}
	return false
}

func machineSpec(name string) (int, int) {
	switch name {
	case "e2-micro":
		return 2, 1024
	case "e2-small":
		return 2, 2048
	case "e2-medium":
		return 2, 4096
	}
	g := reStdType.FindStringSubmatch(name)
	if g == nil {
		return 0, 0
	}
	cpu, _ := strconv.Atoi(g[3])
	perCPU := map[string]int{"standard": 4096, "highmem": 8192, "highcpu": 1024}[g[2]]
	if g[1] == "n1" && g[2] == "standard" {
		perCPU = 3840
	}
	return cpu, cpu * perCPU
}

func projectJSON(p Project) map[string]any {
	parent := p.Parent
	if parent == "" {
		parent = "organizations/1"
	}
	return map[string]any{
		"name": "projects/" + p.Number, "projectId": p.ID, "displayName": p.Name, "state": "ACTIVE",
		"parent": parent, "createTime": "2023-06-01T12:00:00.000Z", "labels": p.Labels,
	}
}

func instanceJSON(proj string, vm VM) map[string]any {
	ni := map[string]any{
		"network":   "https://www.googleapis.com/compute/v1/projects/" + proj + "/global/networks/default",
		"networkIP": fmt.Sprintf("10.0.%d.%d", len(vm.Name)%250, int(vm.Name[0])%250+2),
	}
	if vm.ExternalIP != "" {
		ni["accessConfigs"] = []any{map[string]string{"natIP": vm.ExternalIP}}
	}
	return map[string]any{
		"id":                stableID(proj + "/" + vm.Name),
		"name":              vm.Name,
		"zone":              "https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + vm.Zone,
		"machineType":       "https://www.googleapis.com/compute/v1/projects/" + proj + "/zones/" + vm.Zone + "/machineTypes/" + vm.MachineType,
		"status":            vm.Status,
		"creationTimestamp": "2024-05-01T10:00:00.000-07:00",
		"labels":            vm.Labels,
		"networkInterfaces": []any{ni},
		"disks": []any{map[string]any{"boot": true, "diskSizeGb": fmt.Sprint(vm.DiskGB),
			"licenses": []string{"https://www.googleapis.com/compute/v1/projects/ubuntu-os-cloud/global/licenses/ubuntu-2204-lts"}}},
		"scheduling":      map[string]any{"provisioningModel": "STANDARD"},
		"serviceAccounts": []any{map[string]string{"email": "default@" + proj + ".iam.gserviceaccount.com"}},
	}
}

func writeAggregated(w http.ResponseWriter, field string, byZone map[string][]any) {
	items := map[string]any{}
	keys := make([]string, 0, len(byZone))
	for k := range byZone {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		items[k] = map[string]any{field: byZone[k]}
	}
	items["zones/us-east1-b"] = map[string]any{"warning": map[string]string{"code": "NO_RESULTS_ON_PAGE"}}
	writeJSON(w, map[string]any{"items": items})
}

// page serves items in pages of size n using pageToken / nextPageToken.
func page(w http.ResponseWriter, q map[string][]string, n int, field string, items []any) {
	if n <= 0 {
		n = 1000
	}
	start := 0
	if t := q["pageToken"]; len(t) > 0 {
		start, _ = strconv.Atoi(t[0])
	}
	end := start + n
	if end > len(items) {
		end = len(items)
	}
	out := map[string]any{field: items[start:end]}
	if end < len(items) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	writeJSON(w, out)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, code int, status, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	e := map[string]any{"code": code, "status": status, "message": msg}
	if reason != "" {
		e["details"] = []any{map[string]string{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": reason}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
}

// stableID returns a 19-digit ID derived from s, like Compute Engine IDs.
func stableID(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return fmt.Sprint(1000000000000000000 + h.Sum64()%8000000000000000000)
}
