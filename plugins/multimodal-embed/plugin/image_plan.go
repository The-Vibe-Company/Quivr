package plugin

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type segmentPlan struct {
	segments []quivrplugin.Segment
	inputs   []string
	costs    []int
	visuals  []imageSegmentSpec
}

// imagePlanCache keeps a small, best-effort handoff between segments-only
// calls and vector fill. Each plan belongs to one configuration (an ingester).
// A cache miss, including after restart, uses the normal whole-item planner.
type imagePlanCache struct {
	mu    sync.Mutex
	slots [256]struct {
		key  [32]byte
		plan segmentPlan
	}
}

func imagePlanKey(req *quivrplugin.IngestRequest, images []quivrplugin.IngestBlobPart) [32]byte {
	h := sha256.New()
	var size [8]byte
	writeInt := func(n uint64) {
		binary.LittleEndian.PutUint64(size[:], n)
		_, _ = h.Write(size[:])
	}
	writeString := func(s string) {
		writeInt(uint64(len(s)))
		_, _ = h.Write([]byte(s))
	}
	writeString(req.OrganizationID)
	writeString(req.Version.CorpusID)
	writeString(req.Version.RecordID)
	writeString(req.Version.RecordVersionID)
	writeInt(uint64(len(req.Parts)))
	for _, p := range req.Parts {
		writeString(p.Key)
		writeString(p.Role)
		writeString(p.Text)
	}
	writeInt(uint64(len(images)))
	for _, bp := range images {
		writeString(bp.Key)
		writeString(bp.Role)
		writeString(bp.BlobID)
		writeString(bp.MediaType)
		writeString(bp.SHA256)
		writeInt(uint64(bp.SizeBytes))
		writeInt(uint64(bp.Width))
		writeInt(uint64(bp.Height))
	}
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func (c *imagePlanCache) get(key [32]byte) segmentPlan {
	c.mu.Lock()
	defer c.mu.Unlock()
	slot := &c.slots[key[0]]
	if slot.key == key {
		return slot.plan
	}
	return segmentPlan{}
}

func (c *imagePlanCache) put(key [32]byte, plan segmentPlan) {
	// Budget retained text and per-segment metadata for each slot. Large
	// items still work through the ordinary planner.
	if len(plan.segments) > 32 {
		return
	}
	textBytes := 0
	for _, input := range plan.inputs {
		textBytes += len(input)
	}
	for _, s := range plan.segments {
		textBytes += len(s.LexicalText) + len(s.PartKey) + len(s.SourceSeparator)
		for _, r := range s.SourceRanges {
			textBytes += len(r.PartKey)
		}
	}
	for _, v := range plan.visuals {
		textBytes += len(v.text) + len(v.bp.Role) + len(v.bp.BlobID) + len(v.bp.MediaType) + len(v.bp.SHA256)
	}
	if textBytes > 16<<10 {
		return
	}
	plan.visuals = slices.Clone(plan.visuals)
	for n := range plan.visuals {
		plan.visuals[n].bp.Reference = quivrplugin.BlobReference{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	slot := &c.slots[key[0]]
	slot.key, slot.plan = key, plan
}
