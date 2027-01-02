package contracts

import "regexp"

var serverSlugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidServerSlug(slug string) bool { return serverSlugPattern.MatchString(slug) }
