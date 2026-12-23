package gcp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Resource kinds that can be collected.
const (
	KindProjects = "projects"
	KindVMs      = "vms"
	KindDisks    = "disks"
	KindBuckets  = "buckets"
)

// AllKinds lists every supported resource kind.
var AllKinds = []string{KindProjects, KindVMs, KindDisks, KindBuckets}

// Scope selects which projects to scan.
type Scope struct {
	Organization string   // organization ID: scan every project under it
	Folder       string   // folder ID: scan every project under it
	Projects     []string // explicit project IDs
	Query        string   // Resource Manager search query
}

// Describe returns a human-readable description of the scope.
func (s Scope) Describe() string {
	switch {
	case len(s.Projects) > 0:
		return "projects: " + strings.Join(s.Projects, ", ")
	case s.Organization != "":
		return "organization " + s.Organization
	case s.Folder != "":
		return "folder " + s.Folder
	case s.Query != "":
		return "projects matching: " + s.Query
	default:
		return "all projects visible to the caller"
	}
}

// Options controls a collection run.
type Options struct {
	Scope       Scope
	Kinds       map[string]bool
	Concurrency int
	BucketSize  bool // read sizes from Cloud Monitoring
	BucketIAM   bool // check bucket IAM for public access
	Progress    func(done, total int, project string)
}

// Issue is a problem found during collection that did not stop the run.
type Issue struct {
	Project string
	Kind    string
	Err     string
}

// Result is everything collected in one run.
type Result struct {
	Scope     Scope
	Projects  []Project
	Instances []Instance
	Disks     []Disk
	Buckets   []Bucket

	// ProjectListComplete is true when the project list for the scope was read
	// without errors, so a project missing from it really is gone.
	ProjectListComplete bool
	// Scanned[kind][projectID] is true when that resource kind was fully read
	// in that project. Resources are only reported as deleted for scanned
	// projects.
	Scanned map[string]map[string]bool
	// Disabled[kind] lists projects where the API for kind is not enabled.
	Disabled map[string][]string
	Issues   []Issue
}

// Collect runs the inventory.
func Collect(ctx context.Context, c *Client, opt Options) (*Result, error) {
	res := &Result{
		Scope:    opt.Scope,
		Scanned:  map[string]map[string]bool{},
		Disabled: map[string][]string{},
	}
	for _, k := range AllKinds {
		res.Scanned[k] = map[string]bool{}
	}

	projects, complete, err := listProjects(ctx, c, opt.Scope, res)
	if err != nil {
		return nil, err
	}
	res.ProjectListComplete = complete

	hier := NewHierarchyResolver(c)
	for i := range projects {
		if projects[i].Parent != "" {
			projects[i].ParentPath = hier.Path(ctx, projects[i].Parent)
		}
		res.Scanned[KindProjects][projects[i].ID] = true
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })
	res.Projects = projects

	conc := opt.Concurrency
	if conc <= 0 {
		conc = 8
	}
	mt := NewMachineTypes(c)
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		sem  = make(chan struct{}, conc)
		done int
	)
	record := func(kind, project string, err error) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			res.Scanned[kind][project] = true
			return true
		case IsServiceDisabled(err):
			res.Disabled[kind] = append(res.Disabled[kind], project)
			// Nothing can exist there, so it counts as scanned.
			res.Scanned[kind][project] = true
		default:
			res.Issues = append(res.Issues, Issue{Project: project, Kind: kind, Err: err.Error()})
		}
		return false
	}

	for _, p := range projects {
		p := p
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			if opt.Kinds[KindVMs] {
				insts, err := c.ListInstances(ctx, p.ID)
				if record(KindVMs, p.ID, err) {
					for i := range insts {
						insts[i].VCPUs, insts[i].MemoryMB = mt.Resolve(ctx, p.ID, insts[i].Zone, insts[i].MachineType)
					}
					mu.Lock()
					res.Instances = append(res.Instances, insts...)
					mu.Unlock()
				}
			}
			if opt.Kinds[KindDisks] {
				disks, err := c.ListDisks(ctx, p.ID)
				if record(KindDisks, p.ID, err) {
					mu.Lock()
					res.Disks = append(res.Disks, disks...)
					mu.Unlock()
				}
			}
			if opt.Kinds[KindBuckets] {
				buckets, err := c.ListBuckets(ctx, p.ID)
				if record(KindBuckets, p.ID, err) {
					enrichBuckets(ctx, c, p.ID, buckets, opt, res, &mu)
					mu.Lock()
					res.Buckets = append(res.Buckets, buckets...)
					mu.Unlock()
				}
			}

			mu.Lock()
			done++
			n := done
			mu.Unlock()
			if opt.Progress != nil {
				opt.Progress(n, len(projects), p.ID)
			}
		}()
	}
	wg.Wait()

	sort.Slice(res.Instances, func(i, j int) bool {
		a, b := res.Instances[i], res.Instances[j]
		return a.Project+"/"+a.Name < b.Project+"/"+b.Name
	})
	sort.Slice(res.Disks, func(i, j int) bool {
		a, b := res.Disks[i], res.Disks[j]
		return a.Project+"/"+a.Name < b.Project+"/"+b.Name
	})
	sort.Slice(res.Buckets, func(i, j int) bool {
		a, b := res.Buckets[i], res.Buckets[j]
		return a.Project+"/"+a.Name < b.Project+"/"+b.Name
	})
	for k := range res.Disabled {
		sort.Strings(res.Disabled[k])
	}
	sort.Slice(res.Issues, func(i, j int) bool {
		return res.Issues[i].Project+res.Issues[i].Kind < res.Issues[j].Project+res.Issues[j].Kind
	})
	return res, ctx.Err()
}

func enrichBuckets(ctx context.Context, c *Client, project string, buckets []Bucket, opt Options, res *Result, mu *sync.Mutex) {
	if len(buckets) == 0 {
		return
	}
	if opt.BucketSize {
		metrics, err := c.BucketMetricsForProject(ctx, project)
		if err != nil {
			mu.Lock()
			reason := err.Error()
			if IsServiceDisabled(err) {
				reason = "Cloud Monitoring API is not enabled; bucket sizes left empty"
			}
			res.Issues = append(res.Issues, Issue{Project: project, Kind: "bucket sizes", Err: reason})
			mu.Unlock()
		} else {
			for i := range buckets {
				m := metrics[buckets[i].Name] // missing: empty bucket or too new to report
				buckets[i].SizeBytes = m.Bytes
				buckets[i].ObjectCount = m.Objects
				buckets[i].HasMetrics = true
			}
		}
	}
	if opt.BucketIAM {
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)
		for i := range buckets {
			i := i
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				buckets[i].Public = c.BucketIsPublic(ctx, buckets[i])
			}()
		}
		wg.Wait()
	}
}

func listProjects(ctx context.Context, c *Client, s Scope, res *Result) ([]Project, bool, error) {
	switch {
	case len(s.Projects) > 0:
		var out []Project
		complete := true
		for _, id := range s.Projects {
			p, err := c.GetProject(ctx, id)
			if err != nil {
				if IsNotFound(err) || IsPermissionDenied(err) {
					// Deleted, or no access: either way it is not in the inventory.
					res.Issues = append(res.Issues, Issue{Project: id, Kind: KindProjects, Err: err.Error()})
					continue
				}
				return nil, false, fmt.Errorf("reading project %s: %w", id, err)
			}
			if p.State != "" && p.State != "ACTIVE" {
				continue
			}
			out = append(out, p)
		}
		return out, complete, nil
	case s.Organization != "":
		p, err := c.ProjectsUnder(ctx, "organizations/"+strings.TrimPrefix(s.Organization, "organizations/"))
		return p, err == nil, err
	case s.Folder != "":
		p, err := c.ProjectsUnder(ctx, "folders/"+strings.TrimPrefix(s.Folder, "folders/"))
		return p, err == nil, err
	default:
		p, err := c.SearchProjects(ctx, s.Query)
		return p, err == nil, err
	}
}
