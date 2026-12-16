package contracts

import (
	"regexp"
	"time"
)

// HAServer is a secret-free startup manifest for one durable allocation.
// A prepared manifest says nothing about the availability of a running server.
type HAServer struct {
	ID             string            `json:"id"`
	AllocationID   string            `json:"allocationId"`
	Scope          string            `json:"scope"`
	Slug           string            `json:"slug"`
	State          string            `json:"state"`
	ConfigSHA256   string            `json:"configSha256"`
	ManifestSHA256 string            `json:"manifestSha256"`
	Generation     int64             `json:"generation"`
	CreatedAt      time.Time         `json:"createdAt"`
	Members        [3]HAServerMember `json:"members"`
}

type HAServerMember struct {
	Seat           string         `json:"seat"`
	NodeID         string         `json:"nodeId"`
	Generation     int64          `json:"generation"`
	Initialization string         `json:"initialization"`
	Ports          map[string]int `json:"ports"`
	Replicas       map[string]int `json:"replicas"`
}

// Match the DNS label rule used by project.ValidateDraft without normalizing
// the supplied name. The slug is an immutable identifier.
var serverSlugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidServerSlug(slug string) bool { return serverSlugPattern.MatchString(slug) }
