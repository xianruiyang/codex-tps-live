package codextps

import (
	"bytes"
	"encoding/hex"
	"sort"
	"strings"
)

// Checkpoint IDs are 16-byte digests in JSON hex notation. Keep each digest
// once, with its immutable row. The prefix selects a small sorted slice so
// insertion only shifts pointers in one bucket, even after months of use.
type quotaTable struct {
	buckets [4096][]*quotaCheckpoint
	legacy  map[string]*quotaCheckpoint
	count   int
}

type quotaKey struct {
	digest [16]byte
	legacy string
}

func parseQuotaKey(id string) quotaKey {
	var k quotaKey
	if len(id) == 32 && !strings.ContainsAny(id, "ABCDEF") {
		if _, err := hex.Decode(k.digest[:], []byte(id)); err == nil {
			return k
		}
	}
	// Legacy IDs are opaque and case-sensitive.
	return quotaKey{legacy: id}
}

func (c *quotaCheckpoint) key() quotaKey {
	key := quotaKey{digest: c.digest}
	if c.extra != nil {
		key.legacy = c.extra.legacy
	}
	return key
}

func (c *quotaCheckpoint) id() string {
	if c.extra != nil && c.extra.legacy != "" {
		return c.extra.legacy
	}
	return hex.EncodeToString(c.digest[:])
}

func (c *quotaCheckpoint) lessID(other *quotaCheckpoint) bool {
	if c.key().legacy != "" || other.key().legacy != "" {
		return c.id() < other.id()
	}
	return bytes.Compare(c.digest[:], other.digest[:]) < 0
}

func (t *quotaTable) locate(id [16]byte) (*[]*quotaCheckpoint, int) {
	b := &t.buckets[int(id[0])<<4|int(id[1]>>4)]
	i := sort.Search(len(*b), func(i int) bool { return bytes.Compare((*b)[i].digest[:], id[:]) >= 0 })
	return b, i
}

func (t *quotaTable) get(id string) *quotaCheckpoint {
	k := parseQuotaKey(id)
	if k.legacy != "" {
		return t.legacy[id]
	}
	b, i := t.locate(k.digest)
	if i < len(*b) && (*b)[i].digest == k.digest {
		return (*b)[i]
	}
	return nil
}

func (t *quotaTable) put(c *quotaCheckpoint) {
	if id := c.key().legacy; id != "" {
		if t.legacy == nil {
			t.legacy = make(map[string]*quotaCheckpoint)
		}
		if t.legacy[id] == nil {
			t.count++
		}
		t.legacy[id] = c
		return
	}
	b, i := t.locate(c.digest)
	if i == len(*b) || (*b)[i].digest != c.digest {
		*b = append(*b, nil)
		copy((*b)[i+1:], (*b)[i:])
		t.count++
	}
	(*b)[i] = c
}

func (t *quotaTable) each(visit func(*quotaCheckpoint)) {
	for _, group := range t.buckets[:] {
		for _, c := range group {
			visit(c)
		}
	}
	for _, c := range t.legacy {
		visit(c)
	}
}
