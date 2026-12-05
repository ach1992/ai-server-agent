package executor

import (
	"container/heap"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type runtimeOrderKey struct {
	Rank    int    `json:"r"`
	Created string `json:"c"`
	Kind    string `json:"k"`
	ID      string `json:"i"`
}

func runtimeKey(e RuntimeEntry) runtimeOrderKey {
	return runtimeOrderKey{runtimeRank(e.Status), e.CreatedAt, e.Kind, e.ID}
}
func runtimeKeyLess(a, b runtimeOrderKey) bool {
	if a.Rank != b.Rank {
		return a.Rank < b.Rank
	}
	if a.Created != b.Created {
		return a.Created > b.Created
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.ID > b.ID
}
func runtimePagePrefix(req Request, workspace string) string {
	return fmt.Sprintf("v1.%x.", sha256.Sum256([]byte(req.PrincipalID+"\x00"+req.PrincipalClass+"\x00"+workspace+"\x00"+req.Kind)))
}
func runtimePageCursor(prefix string, e RuntimeEntry) string {
	raw, _ := json.Marshal(runtimeKey(e))
	return prefix + base64.RawURLEncoding.EncodeToString(raw)
}
func runtimePageAfter(prefix, cursor string) (*runtimeOrderKey, error) {
	if cursor == "" {
		return nil, nil
	}
	if !strings.HasPrefix(cursor, prefix) {
		return nil, errors.New("runtime cursor does not match principal, workspace or kind")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(cursor, prefix))
	var key runtimeOrderKey
	if err != nil || len(raw) > 8192 || json.Unmarshal(raw, &key) != nil || key.Rank < 0 || key.Rank > 2 || key.ID == "" || (key.Kind != "task" && key.Kind != "service" && key.Kind != "terminal") {
		return nil, errors.New("invalid runtime page cursor")
	}
	return &key, nil
}

type runtimePageHeap []RuntimeEntry

func (h runtimePageHeap) Len() int { return len(h) }
func (h runtimePageHeap) Less(i, j int) bool {
	return runtimeKeyLess(runtimeKey(h[j]), runtimeKey(h[i]))
}
func (h runtimePageHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *runtimePageHeap) Push(x any)   { *h = append(*h, x.(RuntimeEntry)) }
func (h *runtimePageHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	old[len(old)-1] = RuntimeEntry{}
	*h = old[:len(old)-1]
	return last
}

type runtimePage struct {
	after   *runtimeOrderKey
	limit   int
	entries runtimePageHeap
}

func (p *runtimePage) offer(e RuntimeEntry) {
	key := runtimeKey(e)
	if p.after != nil && !runtimeKeyLess(*p.after, key) {
		return
	}
	if len(p.entries) < p.limit+1 {
		heap.Push(&p.entries, e)
		return
	}
	if runtimeKeyLess(key, runtimeKey(p.entries[0])) {
		p.entries[0] = e
		heap.Fix(&p.entries, 0)
	}
}
func (p *runtimePage) finish(resp *Response, prefix string, budget int) {
	sort.Slice(p.entries, func(i, j int) bool { return runtimeKeyLess(runtimeKey(p.entries[i]), runtimeKey(p.entries[j])) })
	n, used := 0, 0
	for _, entry := range p.entries {
		if n >= p.limit {
			break
		}
		raw, _ := json.Marshal(entry)
		if n > 0 && used+len(raw)+1 > budget {
			break
		}
		n++
		used += len(raw) + 1
	}
	resp.RuntimeEntries = p.entries[:n]
	// A partial observation cannot establish the next ordered key safely.
	// Retry the same page after reconciling inventory/deadline.
	if !resp.Truncated && n < len(p.entries) && n > 0 {
		next := runtimePageCursor(prefix, p.entries[n-1])
		resp.RuntimeNextAfter = &next
		resp.Truncated = true
	}
}
