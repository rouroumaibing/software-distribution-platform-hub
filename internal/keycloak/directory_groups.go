package keycloak

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// AdminEvent is the projection of a Keycloak admin event we consume for the
// group-change poller (session/refresh). Only the fields the poller needs are
// decoded; KC emits more.
type AdminEvent struct {
	Time          int64  `json:"time"` // epoch millis
	OperationType string `json:"operationType"`
	ResourceType  string `json:"resourceType"`
	ResourcePath  string `json:"resourcePath"`
}

// GetUserGroups returns the groups a user is a DIRECT member of (KC Admin
// GET /users/{id}/groups). Unlike the token's `groups` claim this carries
// each group's Keycloak id, but it does NOT include ancestor groups — callers
// that need the inherited view should combine it with GroupIndex
// (ExpandMembership) so a binding written on a parent group keeps matching.
func (c *Client) GetUserGroups(ctx context.Context, userID string) ([]Group, error) {
	if userID == "" {
		return nil, ErrNotFound
	}
	var groups []Group
	status, _, err := c.adminCall(ctx, http.MethodGet,
		"/users/"+url.PathEscape(userID)+"/groups", nil, &groups)
	if err != nil {
		return nil, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return nil, err
	}
	return groups, nil
}

// ListAdminEvents fetches a page of admin events (ascending by time per KC).
// Used by the session group-change poller: group membership / group lifecycle
// changes drive session staleness and id-keyed binding cleanup without
// waiting for the refresh TTL.
func (c *Client) ListAdminEvents(ctx context.Context, first, max int) ([]AdminEvent, error) {
	q := url.Values{}
	q.Set("first", strconv.Itoa(first))
	q.Set("max", strconv.Itoa(max))
	var events []AdminEvent
	status, _, err := c.adminCall(ctx, http.MethodGet, "/admin-events?"+q.Encode(), nil, &events)
	if err != nil {
		return nil, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return nil, err
	}
	return events, nil
}

// GroupIndex loads every group in the realm (walking subGroups) into a
// path→Group map. It backs ExpandMembership: resolving ancestor group ids for
// id-based binding matching without per-group Admin REST round trips. The
// caller owns any caching.
func (c *Client) GroupIndex(ctx context.Context) (map[string]Group, error) {
	index := map[string]Group{}
	first := 0
	const page = 200
	for {
		var top []Group
		status, _, err := c.adminCall(ctx, http.MethodGet,
			"/groups?first="+strconv.Itoa(first)+"&max="+strconv.Itoa(page), nil, &top)
		if err != nil {
			return nil, err
		}
		if err := mapAdminStatus(status, nil); err != nil {
			return nil, err
		}
		for _, g := range top {
			indexGroup(index, g, "")
		}
		if len(top) < page {
			break
		}
		first += page
	}
	return index, nil
}

// indexGroup flattens one subtree into the index. KC paths are authoritative
// when present; subGroup entries sometimes omit path, so it is synthesized
// from the parent path when missing.
func indexGroup(index map[string]Group, g Group, parentPath string) {
	if g.Path == "" {
		g.Path = parentPath + "/" + g.Name
	}
	index[g.Path] = g
	for _, sub := range g.SubGroups {
		indexGroup(index, sub, g.Path)
	}
}

// ExpandMembership turns direct memberships into the inherited identity view:
// every direct group contributes its own path and id, every ancestor
// contributes its path and id (resolved via index). This mirrors what the
// token `groups` claim carries for paths, and adds the id half id-keyed
// binding matching needs. Duplicates are collapsed.
func ExpandMembership(direct []Group, index map[string]Group) (paths, ids []string) {
	seenP := map[string]struct{}{}
	seenI := map[string]struct{}{}
	add := func(p, id string) {
		if p != "" {
			if _, ok := seenP[p]; !ok {
				seenP[p] = struct{}{}
				paths = append(paths, p)
			}
		}
		if id != "" {
			if _, ok := seenI[id]; !ok {
				seenI[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	for _, g := range direct {
		add(g.Path, g.ID)
		// Ancestor chain: /a/b/c → /a, /a/b. Resolve each ancestor's id from
		// the index; an unknown ancestor (group tree changed mid-refresh)
		// still contributes its path so path-based legacy matching holds.
		p := g.Path
		for {
			slash := strings.LastIndex(p, "/")
			if slash <= 0 {
				break
			}
			p = p[:slash]
			if p == "" {
				break
			}
			parent, known := index[p]
			if known {
				add(p, parent.ID)
			} else {
				add(p, "")
			}
		}
	}
	return paths, ids
}
