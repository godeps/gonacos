package auth

import (
	"net/url"
	"strings"
)

// ConfigResource returns the permission resource for a configuration. Empty
// namespace is the public namespace. Segments are URL-escaped so names with
// colons or slashes cannot collide with another namespace/group/data ID.
func ConfigResource(namespaceID, groupName, dataID string) string {
	namespaceID = strings.TrimSpace(namespaceID)
	if namespaceID == "" {
		namespaceID = "public"
	}
	return escapeResourceSegment(namespaceID) + ":" + escapeResourceSegment(strings.TrimSpace(groupName)) +
		":config/" + escapeResourceSegment(strings.TrimSpace(dataID))
}

// resourceMatches preserves exact matching for every existing resource type.
// Config permissions also support an entire namespace, group, or data-ID
// segment of "*". Partial globs never cross scope boundaries.
func resourceMatches(pattern, resource string) bool {
	if pattern == resource {
		return true
	}
	p, r := strings.SplitN(pattern, ":", 3), strings.SplitN(resource, ":", 3)
	if len(p) != 3 || len(r) != 3 || !strings.HasPrefix(p[2], "config/") || !strings.HasPrefix(r[2], "config/") {
		return false
	}
	return segmentMatches(p[0], r[0]) && segmentMatches(p[1], r[1]) &&
		segmentMatches(strings.TrimPrefix(p[2], "config/"), strings.TrimPrefix(r[2], "config/"))
}

func segmentMatches(pattern, value string) bool {
	return pattern == "*" || pattern == value
}

func escapeResourceSegment(value string) string {
	return strings.ReplaceAll(url.PathEscape(value), ":", "%3A")
}
