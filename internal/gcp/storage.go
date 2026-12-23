package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"time"
)

// Bucket is a Cloud Storage bucket.
type Bucket struct {
	Project                string
	Name                   string
	Location               string
	LocationType           string
	StorageClass           string
	Created                string
	Updated                string
	Versioning             bool
	UniformAccess          bool
	PublicAccessPrevention string
	SoftDeleteDays         float64
	LifecycleRules         int
	Autoclass              bool
	RetentionDays          float64
	Labels                 map[string]string

	// Filled in separately.
	SizeBytes   float64 // from Cloud Monitoring
	ObjectCount int64
	HasMetrics  bool   // size/object count were read
	Public      string // "Yes", "No" or "" when unknown
}

type bucketJSON struct {
	Name         string            `json:"name"`
	Location     string            `json:"location"`
	LocationType string            `json:"locationType"`
	StorageClass string            `json:"storageClass"`
	TimeCreated  string            `json:"timeCreated"`
	Updated      string            `json:"updated"`
	Labels       map[string]string `json:"labels"`
	Versioning   struct {
		Enabled bool `json:"enabled"`
	} `json:"versioning"`
	IAMConfiguration struct {
		UniformBucketLevelAccess struct {
			Enabled bool `json:"enabled"`
		} `json:"uniformBucketLevelAccess"`
		PublicAccessPrevention string `json:"publicAccessPrevention"`
	} `json:"iamConfiguration"`
	SoftDeletePolicy struct {
		RetentionDurationSeconds string `json:"retentionDurationSeconds"`
	} `json:"softDeletePolicy"`
	RetentionPolicy struct {
		RetentionPeriod string `json:"retentionPeriod"`
	} `json:"retentionPolicy"`
	Lifecycle struct {
		Rule []json.RawMessage `json:"rule"`
	} `json:"lifecycle"`
	Autoclass struct {
		Enabled bool `json:"enabled"`
	} `json:"autoclass"`
}

// ListBuckets returns all buckets in a project.
func (c *Client) ListBuckets(ctx context.Context, project string) ([]Bucket, error) {
	var out []Bucket
	params := url.Values{"project": {project}, "maxResults": {"1000"}, "projection": {"noAcl"}}
	err := c.List(ctx, c.endpoint("storage")+"/b", params, "", func(body json.RawMessage) (string, error) {
		var r struct {
			Items         []bucketJSON `json:"items"`
			NextPageToken string       `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "", err
		}
		for _, b := range r.Items {
			out = append(out, Bucket{
				Project:                project,
				Name:                   b.Name,
				Location:               b.Location,
				LocationType:           b.LocationType,
				StorageClass:           b.StorageClass,
				Created:                b.TimeCreated,
				Updated:                b.Updated,
				Versioning:             b.Versioning.Enabled,
				UniformAccess:          b.IAMConfiguration.UniformBucketLevelAccess.Enabled,
				PublicAccessPrevention: b.IAMConfiguration.PublicAccessPrevention,
				SoftDeleteDays:         secondsToDays(b.SoftDeletePolicy.RetentionDurationSeconds),
				RetentionDays:          secondsToDays(b.RetentionPolicy.RetentionPeriod),
				LifecycleRules:         len(b.Lifecycle.Rule),
				Autoclass:              b.Autoclass.Enabled,
				Labels:                 b.Labels,
			})
		}
		return r.NextPageToken, nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

func secondsToDays(s string) float64 {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return n / 86400
}

// BucketIsPublic checks the bucket IAM policy for allUsers or
// allAuthenticatedUsers. It returns "Yes", "No", or "" when it cannot tell.
func (c *Client) BucketIsPublic(ctx context.Context, b Bucket) string {
	if b.PublicAccessPrevention == "enforced" {
		return "No"
	}
	var pol struct {
		Bindings []struct {
			Members []string `json:"members"`
		} `json:"bindings"`
	}
	u := c.endpoint("storage") + "/b/" + url.PathEscape(b.Name) + "/iam"
	if err := c.Get(ctx, u, nil, &pol); err != nil {
		return ""
	}
	for _, bind := range pol.Bindings {
		for _, m := range bind.Members {
			if m == "allUsers" || m == "allAuthenticatedUsers" {
				return "Yes"
			}
		}
	}
	return "No"
}

// BucketMetrics is the latest size and object count of one bucket.
type BucketMetrics struct {
	Bytes   float64
	Objects int64
}

// BucketMetricsForProject reads storage/total_bytes and storage/object_count
// from Cloud Monitoring for every bucket in project. GCS reports these about
// once a day, so the values can be up to a day old.
func (c *Client) BucketMetricsForProject(ctx context.Context, project string) (map[string]BucketMetrics, error) {
	out := map[string]BucketMetrics{}
	sizes, err := c.latestPerBucket(ctx, project, "storage.googleapis.com/storage/total_bytes")
	if err != nil {
		return nil, err
	}
	counts, err := c.latestPerBucket(ctx, project, "storage.googleapis.com/storage/object_count")
	if err != nil {
		return nil, err
	}
	for b, v := range sizes {
		m := out[b]
		m.Bytes = v
		out[b] = m
	}
	for b, v := range counts {
		m := out[b]
		m.Objects = int64(v)
		out[b] = m
	}
	return out, nil
}

// latestPerBucket returns, per bucket, the sum over storage classes of the
// most recent value of metric in the last three days.
func (c *Client) latestPerBucket(ctx context.Context, project, metric string) (map[string]float64, error) {
	end := time.Now().UTC()
	start := end.Add(-72 * time.Hour)
	params := url.Values{
		"filter": {fmt.Sprintf(`metric.type = %q AND resource.type = "gcs_bucket" AND resource.labels.project_id = %q`,
			metric, project)},
		"interval.startTime":             {start.Format(time.RFC3339)},
		"interval.endTime":               {end.Format(time.RFC3339)},
		"aggregation.alignmentPeriod":    {"259200s"},
		"aggregation.perSeriesAligner":   {"ALIGN_NEXT_OLDER"},
		"aggregation.crossSeriesReducer": {"REDUCE_SUM"},
		"aggregation.groupByFields":      {"resource.labels.bucket_name"},
		"view":                           {"FULL"},
		"pageSize":                       {"1000"},
	}
	out := map[string]float64{}
	u := c.endpoint("monitoring") + "/projects/" + url.PathEscape(project) + "/timeSeries"
	err := c.List(ctx, u, params, "", func(body json.RawMessage) (string, error) {
		var r struct {
			TimeSeries []struct {
				Resource struct {
					Labels map[string]string `json:"labels"`
				} `json:"resource"`
				Points []struct {
					Value struct {
						DoubleValue *float64 `json:"doubleValue"`
						Int64Value  *string  `json:"int64Value"`
					} `json:"value"`
				} `json:"points"`
			} `json:"timeSeries"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return "", err
		}
		for _, ts := range r.TimeSeries {
			if len(ts.Points) == 0 {
				continue
			}
			p := ts.Points[0] // newest first
			var v float64
			switch {
			case p.Value.DoubleValue != nil:
				v = *p.Value.DoubleValue
			case p.Value.Int64Value != nil:
				v, _ = strconv.ParseFloat(*p.Value.Int64Value, 64)
			}
			out[ts.Resource.Labels["bucket_name"]] += v
		}
		return r.NextPageToken, nil
	})
	return out, err
}
