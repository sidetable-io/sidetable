package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

// Project is a Google Cloud project.
type Project struct {
	ID         string
	Number     string
	Name       string
	State      string
	Parent     string // e.g. folders/123 or organizations/456
	ParentPath string // e.g. "example.com / Prod / Apps"
	CreateTime string
	Labels     map[string]string
}

type projectJSON struct {
	Name        string            `json:"name"` // projects/123
	Parent      string            `json:"parent"`
	ProjectID   string            `json:"projectId"`
	State       string            `json:"state"`
	DisplayName string            `json:"displayName"`
	CreateTime  string            `json:"createTime"`
	Labels      map[string]string `json:"labels"`
}

func (p projectJSON) toProject() Project {
	return Project{
		ID:         p.ProjectID,
		Number:     strings.TrimPrefix(p.Name, "projects/"),
		Name:       p.DisplayName,
		State:      p.State,
		Parent:     p.Parent,
		CreateTime: p.CreateTime,
		Labels:     p.Labels,
	}
}

// SearchProjects returns every active project the caller can see, filtered by
// an optional Resource Manager search query (for example "labels.env:prod").
func (c *Client) SearchProjects(ctx context.Context, query string) ([]Project, error) {
	q := "state:ACTIVE"
	if strings.TrimSpace(query) != "" {
		q += " AND (" + query + ")"
	}
	var out []Project
	err := c.List(ctx, c.endpoint("crm")+"/projects:search", url.Values{"query": {q}, "pageSize": {"500"}}, "",
		func(body json.RawMessage) (string, error) {
			var r struct {
				Projects      []projectJSON `json:"projects"`
				NextPageToken string        `json:"nextPageToken"`
			}
			if err := json.Unmarshal(body, &r); err != nil {
				return "", err
			}
			for _, p := range r.Projects {
				out = append(out, p.toProject())
			}
			return r.NextPageToken, nil
		})
	return out, err
}

// GetProject fetches one project by ID.
func (c *Client) GetProject(ctx context.Context, id string) (Project, error) {
	var p projectJSON
	if err := c.Get(ctx, c.endpoint("crm")+"/projects/"+url.PathEscape(id), nil, &p); err != nil {
		return Project{}, err
	}
	return p.toProject(), nil
}

// ProjectsUnder returns all active projects below parent ("organizations/N" or
// "folders/N"), walking sub-folders recursively.
func (c *Client) ProjectsUnder(ctx context.Context, parent string) ([]Project, error) {
	var out []Project
	queue := []string{parent}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		err := c.List(ctx, c.endpoint("crm")+"/projects", url.Values{"parent": {cur}, "pageSize": {"500"}}, "",
			func(body json.RawMessage) (string, error) {
				var r struct {
					Projects      []projectJSON `json:"projects"`
					NextPageToken string        `json:"nextPageToken"`
				}
				if err := json.Unmarshal(body, &r); err != nil {
					return "", err
				}
				for _, p := range r.Projects {
					if p.State == "" || p.State == "ACTIVE" {
						out = append(out, p.toProject())
					}
				}
				return r.NextPageToken, nil
			})
		if err != nil {
			return out, fmt.Errorf("listing projects in %s: %w", cur, err)
		}

		err = c.List(ctx, c.endpoint("crm")+"/folders", url.Values{"parent": {cur}, "pageSize": {"500"}}, "",
			func(body json.RawMessage) (string, error) {
				var r struct {
					Folders []struct {
						Name  string `json:"name"`
						State string `json:"state"`
					} `json:"folders"`
					NextPageToken string `json:"nextPageToken"`
				}
				if err := json.Unmarshal(body, &r); err != nil {
					return "", err
				}
				for _, f := range r.Folders {
					if f.State == "" || f.State == "ACTIVE" {
						queue = append(queue, f.Name)
					}
				}
				return r.NextPageToken, nil
			})
		if err != nil {
			return out, fmt.Errorf("listing folders in %s: %w", cur, err)
		}
	}
	return out, nil
}

// HierarchyResolver turns folder and organization IDs into readable paths.
type HierarchyResolver struct {
	c     *Client
	mu    sync.Mutex
	cache map[string]node
}

type node struct {
	name   string
	parent string
}

// NewHierarchyResolver returns a resolver backed by c.
func NewHierarchyResolver(c *Client) *HierarchyResolver {
	return &HierarchyResolver{c: c, cache: map[string]node{}}
}

// Path returns "Org / Folder / Sub-folder" for a parent resource name. Parts
// the caller cannot read are shown as their resource name.
func (h *HierarchyResolver) Path(ctx context.Context, parent string) string {
	var parts []string
	cur := parent
	for i := 0; cur != "" && i < 12; i++ {
		n := h.lookup(ctx, cur)
		parts = append([]string{n.name}, parts...)
		cur = n.parent
	}
	return strings.Join(parts, " / ")
}

func (h *HierarchyResolver) lookup(ctx context.Context, res string) node {
	h.mu.Lock()
	if n, ok := h.cache[res]; ok {
		h.mu.Unlock()
		return n
	}
	h.mu.Unlock()

	n := node{name: res}
	switch {
	case strings.HasPrefix(res, "folders/"):
		var f struct {
			DisplayName string `json:"displayName"`
			Parent      string `json:"parent"`
		}
		if err := h.c.Get(ctx, h.c.endpoint("crm")+"/"+res, nil, &f); err == nil {
			n = node{name: f.DisplayName, parent: f.Parent}
		}
	case strings.HasPrefix(res, "organizations/"):
		var o struct {
			DisplayName string `json:"displayName"`
		}
		if err := h.c.Get(ctx, h.c.endpoint("crm")+"/"+res, nil, &o); err == nil && o.DisplayName != "" {
			n = node{name: o.DisplayName}
		}
	}
	h.mu.Lock()
	h.cache[res] = n
	h.mu.Unlock()
	return n
}
