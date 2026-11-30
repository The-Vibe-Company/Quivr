package weaviate

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// ModalityCenteringMode selects opt-in first-order modality-gap correction
// across corpora sharing one cosine vector space.
type ModalityCenteringMode string

const (
	// ModalityCenteringOff disables modality-gap centering (the default).
	ModalityCenteringOff ModalityCenteringMode = "off"
	// ModalityCenteringFirstOrder applies GR-CLIP-style first-order centering:
	// s' = cos(q, d) - beta * <q_hat, mu_c>.
	ModalityCenteringFirstOrder ModalityCenteringMode = "first_order"
)

const (
	// DefaultModalityCenteringBeta is the default scaling factor on <q_hat, mu_c>.
	DefaultModalityCenteringBeta = 1.0
	// MaxModalityCenteringBeta bounds the first-order correction weight.
	MaxModalityCenteringBeta = 2.0
	// DefaultModalityCenteringSample is the default maximum number of stored
	// vectors read per (space, corpus, generation) to estimate its centroid.
	DefaultModalityCenteringSample = 4096
	// MaxModalityCenteringSample caps per-corpus centroid sampling cost.
	MaxModalityCenteringSample = 65536

	centroidPageSize          = 256
	centroidPageResponseLimit = 16 << 20
	centroidSampleTimeout     = 30 * time.Second
	centroidRetryBackoff      = 30 * time.Second
	maxCentroidSamplers       = 4
	maxCentroidEntries        = 4096
)

// ModalityCenteringConfig configures opt-in first-order modality-gap centering
// on a Store.
type ModalityCenteringConfig struct {
	Mode   ModalityCenteringMode
	Beta   float64
	Sample int
}

type registeredCenterer struct {
	centerer *modalityCenterer
	cleanup  runtime.Cleanup
}

type centererCleanupArg struct {
	wp       weak.Pointer[Store]
	centerer *modalityCenterer
}

type centererRegistry struct {
	mu      sync.RWMutex
	entries map[weak.Pointer[Store]]registeredCenterer
}

var (
	activeCenterers atomic.Int64
	storeCenterers  = centererRegistry{
		entries: make(map[weak.Pointer[Store]]registeredCenterer),
	}
)

func cleanupCenterer(arg centererCleanupArg) {
	storeCenterers.mu.Lock()
	if cur, ok := storeCenterers.entries[arg.wp]; ok && cur.centerer == arg.centerer {
		delete(storeCenterers.entries, arg.wp)
		activeCenterers.Add(-1)
	}
	storeCenterers.mu.Unlock()
	arg.centerer.cancelOnly()
}

// SetModalityCentering configures opt-in GR-CLIP first-order modality-gap
// centering on s for multi-corpus semantic searches sharing one cosine space.
// Passing ModalityCenteringOff (or an empty Mode) disables centering and stops
// any active background samplers for s. The returned stop function cancels
// background samplers, waits for them to exit, and releases cached centroids.
func (s *Store) SetModalityCentering(cfg ModalityCenteringConfig) func() {
	if s == nil {
		return func() {}
	}
	wp := weak.Make(s)

	var prev *modalityCenterer
	var prevCleanup runtime.Cleanup
	storeCenterers.mu.Lock()
	if cur, ok := storeCenterers.entries[wp]; ok {
		prev = cur.centerer
		prevCleanup = cur.cleanup
		delete(storeCenterers.entries, wp)
		activeCenterers.Add(-1)
	}
	if cfg.Mode != ModalityCenteringFirstOrder {
		storeCenterers.mu.Unlock()
		if prev != nil {
			prevCleanup.Stop()
			prev.close()
		}
		return func() {}
	}
	c := newModalityCenterer(cfg)
	cleanup := runtime.AddCleanup(s, cleanupCenterer, centererCleanupArg{wp: wp, centerer: c})
	storeCenterers.entries[wp] = registeredCenterer{centerer: c, cleanup: cleanup}
	activeCenterers.Add(1)
	storeCenterers.mu.Unlock()

	if prev != nil {
		prevCleanup.Stop()
		prev.close()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			cleanup.Stop()
			storeCenterers.mu.Lock()
			if cur, ok := storeCenterers.entries[wp]; ok && cur.centerer == c {
				delete(storeCenterers.entries, wp)
				activeCenterers.Add(-1)
			}
			storeCenterers.mu.Unlock()
			c.close()
		})
	}
}

func (s *Store) modalityCenterer() *modalityCenterer {
	if s == nil || activeCenterers.Load() == 0 {
		return nil
	}
	wp := weak.Make(s)
	storeCenterers.mu.RLock()
	reg, ok := storeCenterers.entries[wp]
	storeCenterers.mu.RUnlock()
	if !ok {
		return nil
	}
	return reg.centerer
}

// activeModalityCenterer returns the Store's modality centerer when this
// request is eligible: centering is enabled, the request is a comparable
// semantic search on a cosine space, and at least two distinct corpora are
// being searched. Single-corpus, lexical, hybrid, and mixed-space/metric
// searches return nil.
func (s *Store) activeModalityCenterer(routes []retrieval.Route, q retrieval.Request) *modalityCenterer {
	c := s.modalityCenterer()
	if c == nil || !comparableSemanticScores(routes, q) || !hasDistinctCorpora(routes) {
		return nil
	}
	_, metric := routeSpace(routes[0], q.Space)
	if metric != "cosine" {
		return nil
	}
	return c
}

func hasDistinctCorpora(routes []retrieval.Route) bool {
	if len(routes) < 2 {
		return false
	}
	first := routes[0].CorpusID
	for _, r := range routes[1:] {
		if r.CorpusID != first {
			return true
		}
	}
	return false
}

type centroidSlot struct {
	organization string
	corpusID     string
	spaceID      string
}

type centroidKey struct {
	organization string
	corpusID     string
	generationID string
	collection   string
	spaceID      string
	vectorName   string
}

func (k centroidKey) slot() centroidSlot {
	return centroidSlot{
		organization: k.organization,
		corpusID:     k.corpusID,
		spaceID:      k.spaceID,
	}
}

type modalityCentroid struct {
	mean  []float32
	count int
}

type corpusCentroids struct {
	overall    []float32
	count      int
	byModality map[string]modalityCentroid
}

// dot computes <q_hat, mu> for the requested modalities without allocating.
// When qModalities is empty or the corpus has no projected modality tags, it
// uses the per-(space, corpus) centroid (equivalent for single-modality
// corpora).
func (cc *corpusCentroids) dot(q []float32, invQNorm float64, qModalities []string) (float64, bool) {
	if cc == nil || cc.count == 0 || len(cc.overall) == 0 || len(cc.overall) != len(q) {
		return 0, false
	}
	if len(qModalities) == 0 || len(cc.byModality) == 0 {
		return dotProduct(q, cc.overall) * invQNorm, true
	}
	if len(qModalities) == 1 {
		mc, ok := cc.byModality[qModalities[0]]
		if !ok || mc.count == 0 || len(mc.mean) != len(q) {
			return 0, false
		}
		return dotProduct(q, mc.mean) * invQNorm, true
	}
	var weightedSum float64
	var totalWeight int
	for i, mod := range qModalities {
		if slices.Contains(qModalities[:i], mod) {
			continue
		}
		mc, ok := cc.byModality[mod]
		if !ok || mc.count == 0 || len(mc.mean) != len(q) {
			continue
		}
		weightedSum += float64(mc.count) * dotProduct(q, mc.mean)
		totalWeight += mc.count
	}
	if totalWeight == 0 {
		return 0, false
	}
	return (weightedSum / float64(totalWeight)) * invQNorm, true
}

type centroidEntry struct {
	centroids  *corpusCentroids
	ready      bool
	inFlight   bool
	retryAfter time.Time
	lastSeen   time.Time
}

type modalityCenterer struct {
	beta         float64
	sample       int
	retryBackoff time.Duration
	now          func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu            sync.RWMutex
	closed        bool
	activeWorkers int
	entries       map[centroidKey]*centroidEntry
	latest        map[centroidSlot]centroidKey
}

func newModalityCenterer(cfg ModalityCenteringConfig) *modalityCenterer {
	beta := cfg.Beta
	if math.IsNaN(beta) || math.IsInf(beta, 0) || beta < 0 {
		beta = DefaultModalityCenteringBeta
	} else if beta > MaxModalityCenteringBeta {
		beta = MaxModalityCenteringBeta
	}
	sample := cfg.Sample
	if sample <= 0 {
		sample = DefaultModalityCenteringSample
	} else if sample > MaxModalityCenteringSample {
		sample = MaxModalityCenteringSample
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &modalityCenterer{
		beta:         beta,
		sample:       sample,
		retryBackoff: centroidRetryBackoff,
		now:          time.Now,
		ctx:          ctx,
		cancel:       cancel,
		entries:      make(map[centroidKey]*centroidEntry),
		latest:       make(map[centroidSlot]centroidKey),
	}
}

func (c *modalityCenterer) cancelOnly() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cancel()
}

func (c *modalityCenterer) close() {
	c.cancelOnly()
	c.wg.Wait()
}

// apply subtracts beta * <q_hat, mu_c> from each route's candidate scores when
// every hit-bearing route has a cached centroid of matching dimension. Any
// missing or stale-generation centroids trigger lazy background sampling off
// the query path; until ready, scores are left untouched and never block.
func (c *modalityCenterer) apply(ctx context.Context, s *Store, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, results [][]content.Candidate) {
	qVec, err := q.QueryVector(ctx)
	if err != nil || len(qVec) == 0 {
		return
	}
	invNorm, ok := inverseL2Norm(qVec)
	if !ok {
		return
	}
	space, _ := routeSpace(routes[0], q.Space)
	var offsetsBuf [maxTenantSearches]float64
	offsets := offsetsBuf[:]
	if len(routes) > len(offsets) {
		offsets = make([]float64, len(routes))
	} else {
		offsets = offsets[:len(routes)]
	}
	allReady := true
	for i, route := range routes {
		key := centroidKey{
			organization: scope.Organization,
			corpusID:     route.CorpusID,
			generationID: route.Generation.ID,
			collection:   route.Generation.Collection,
			spaceID:      space,
			vectorName:   s.VectorName(route.Generation, space),
		}
		dot, ready := c.dotOrTrigger(s, key, route, qVec, invNorm, q.Modalities)
		if len(results[i]) == 0 {
			continue
		}
		if !ready {
			allReady = false
		} else {
			offsets[i] = c.beta * dot
		}
	}
	if !allReady {
		return
	}
	for i := range results {
		offset := offsets[i]
		if offset == 0 || math.IsNaN(offset) || math.IsInf(offset, 0) {
			continue
		}
		for j := range results[i] {
			results[i][j].Score -= offset
		}
	}
}

func (c *modalityCenterer) dotOrTrigger(s *Store, key centroidKey, route retrieval.Route, q []float32, invQNorm float64, qModalities []string) (float64, bool) {
	c.mu.RLock()
	entry := c.entries[key]
	if entry != nil && entry.ready {
		cc := entry.centroids
		c.mu.RUnlock()
		return cc.dot(q, invQNorm, qModalities)
	}
	c.mu.RUnlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, false
	}
	now := c.now()
	slot := key.slot()
	if prevKey, ok := c.latest[slot]; ok && prevKey != key {
		if prev := c.entries[prevKey]; prev != nil && !prev.inFlight {
			delete(c.entries, prevKey)
		}
	}
	c.latest[slot] = key

	entry = c.entries[key]
	if entry != nil && entry.ready {
		entry.lastSeen = now
		cc := entry.centroids
		c.mu.Unlock()
		return cc.dot(q, invQNorm, qModalities)
	}
	if entry == nil {
		if len(c.entries) >= maxCentroidEntries {
			c.evictLocked()
		}
		entry = &centroidEntry{lastSeen: now}
		c.entries[key] = entry
	} else {
		entry.lastSeen = now
	}
	if !entry.inFlight && !now.Before(entry.retryAfter) && c.activeWorkers < maxCentroidSamplers {
		entry.inFlight = true
		c.activeWorkers++
		c.wg.Add(1)
		go c.sampleAsync(s, key, route)
	}
	c.mu.Unlock()
	return 0, false
}

// evictLocked drops the least-recently-seen non-in-flight entry. Caller holds c.mu.
func (c *modalityCenterer) evictLocked() {
	var oldestKey centroidKey
	var oldestTime time.Time
	found := false
	for k, e := range c.entries {
		if e.inFlight {
			continue
		}
		if !found || e.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = e.lastSeen
			found = true
		}
	}
	if found {
		delete(c.entries, oldestKey)
		if latestKey, ok := c.latest[oldestKey.slot()]; ok && latestKey == oldestKey {
			delete(c.latest, oldestKey.slot())
		}
	}
}

func (c *modalityCenterer) sampleAsync(s *Store, key centroidKey, route retrieval.Route) {
	defer c.wg.Done()

	var (
		cc  *corpusCentroids
		err error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				logRecoveredPanic(c.ctx, "modality_centroid_sample", r)
				err = retrieval.ErrUnavailable
			}
		}()
		sampleCtx, cancel := context.WithTimeout(c.ctx, centroidSampleTimeout)
		defer cancel()
		cc, err = s.sampleRouteCentroids(sampleCtx, key, route, c.sample)
	}()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeWorkers--

	entry := c.entries[key]
	if entry == nil {
		return
	}
	entry.inFlight = false
	if c.closed || c.latest[key.slot()] != key {
		delete(c.entries, key)
		return
	}
	if err != nil {
		if c.ctx.Err() == nil {
			slog.Warn("modality centroid sampling failed",
				"component", "weaviate",
				"corpus_id", key.corpusID,
				"generation_id", key.generationID,
				"space_id", key.spaceID,
				"error", err,
			)
		}
		entry.retryAfter = c.now().Add(c.retryBackoff)
		return
	}
	if cc == nil || cc.count == 0 {
		entry.retryAfter = c.now().Add(c.retryBackoff)
		return
	}
	entry.centroids = cc
	entry.ready = true
	entry.retryAfter = time.Time{}
	entry.lastSeen = c.now()
	// Prune any older generation for this (org, corpus, space) slot.
	slot := key.slot()
	for k, e := range c.entries {
		if k != key && k.slot() == slot && !e.inFlight {
			delete(c.entries, k)
		}
	}
}

type sampledObject struct {
	id           string
	organization string
	corpusID     string
	generationID string
	modality     string
	vector       []float32
}

// sampleRouteCentroids scans up to sample stored vectors for one (space,
// corpus, generation) route using Weaviate's cursor API and computes its
// unit-vector mean centroid(s).
func (s *Store) sampleRouteCentroids(ctx context.Context, key centroidKey, route retrieval.Route, sample int) (*corpusCentroids, error) {
	if !className.MatchString(key.collection) {
		return nil, errors.New("invalid projection collection")
	}
	tctx, err := tenantContext(ctx, key.collection, key.organization, key.corpusID, key.generationID)
	if err != nil {
		return nil, err
	}
	hasTenant := tenantFrom(tctx) != ""
	acc := newCentroidAccumulator()
	maxScanned := max(sample*4, DefaultModalityCenteringSample)
	after := ""
	scanned := 0

	for acc.total < sample && scanned < maxScanned {
		if err := tctx.Err(); err != nil {
			return nil, err
		}
		limit := min(centroidPageSize, sample-acc.total)
		var page []sampledObject
		if s.grpc != nil {
			page, err = s.grpcSamplePage(tctx, key, hasTenant, route.Generation.ModalityProjected, after, limit)
		} else {
			page, err = s.restSamplePage(tctx, key, hasTenant, route.Generation.ModalityProjected, after, limit)
		}
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		lastID := ""
		for _, obj := range page {
			scanned++
			if obj.id != "" {
				lastID = obj.id
			}
			if !hasTenant {
				if obj.organization != key.organization || obj.corpusID != key.corpusID || obj.generationID != key.generationID {
					continue
				}
			}
			if len(obj.vector) == 0 {
				continue
			}
			if acc.add(obj.vector, obj.modality) && acc.total >= sample {
				break
			}
		}
		if len(page) < limit || lastID == "" || lastID == after {
			break
		}
		after = lastID
	}
	return acc.build(), nil
}

func (s *Store) grpcSamplePage(ctx context.Context, key centroidKey, hasTenant, modalityProjected bool, after string, limit int) ([]sampledObject, error) {
	var props []string
	if !hasTenant {
		props = append(props, "organization", "corpusId", "generationId")
	}
	if modalityProjected {
		props = append(props, modalityProperty)
	}
	req := &pb.SearchRequest{
		Collection:  key.collection,
		Limit:       uint32(limit),
		After:       after,
		Uses_127Api: true,
		Metadata: &pb.MetadataRequest{
			Uuid:    true,
			Vectors: []string{key.vectorName},
		},
	}
	if len(props) > 0 {
		req.Properties = &pb.PropertiesRequest{NonRefProperties: props}
	}
	results, err := s.grpcSearch(ctx, req, telemetry.OpRead, centroidPageResponseLimit, false)
	if err != nil {
		return nil, err
	}
	out := make([]sampledObject, 0, len(results))
	for _, res := range results {
		m := res.GetMetadata()
		id := m.GetId()
		if raw := m.GetIdAsBytes(); len(raw) == 16 {
			id = fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
		}
		var vec []float32
		for _, v := range m.GetVectors() {
			if v.GetName() != key.vectorName {
				continue
			}
			if v.GetType() != pb.Vectors_VECTOR_TYPE_SINGLE_FP32 && v.GetType() != pb.Vectors_VECTOR_TYPE_UNSPECIFIED {
				continue
			}
			vec = decodeFP32Vector(v.GetVectorBytes())
			break
		}
		fields := res.GetProperties().GetNonRefProps().GetFields()
		item := sampledObject{
			id:     id,
			vector: vec,
		}
		if !hasTenant {
			item.organization = fields["organization"].GetTextValue()
			item.corpusID = fields["corpusId"].GetTextValue()
			item.generationID = fields["generationId"].GetTextValue()
		}
		if modalityProjected {
			item.modality = fields[modalityProperty].GetTextValue()
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Store) restSamplePage(ctx context.Context, key centroidKey, hasTenant, modalityProjected bool, after string, limit int) ([]sampledObject, error) {
	path := "/v1/objects?class=" + key.collection + "&limit=" + strconv.Itoa(limit) + "&include=vector"
	if after != "" {
		path += "&after=" + url.QueryEscape(after)
	}
	path = tenantPath(ctx, path)

	var resp struct {
		Objects []struct {
			ID         string               `json:"id"`
			Properties map[string]any       `json:"properties"`
			Vectors    map[string][]float32 `json:"vectors"`
			Vector     []float32            `json:"vector"`
		} `json:"objects"`
	}
	if _, err := s.callLimit(ctx, http.MethodGet, path, nil, &resp, centroidPageResponseLimit); err != nil {
		return nil, err
	}
	out := make([]sampledObject, 0, len(resp.Objects))
	for _, obj := range resp.Objects {
		vec := obj.Vectors[key.vectorName]
		if len(vec) == 0 && key.vectorName == legacyVector && len(obj.Vector) > 0 {
			vec = obj.Vector
		}
		item := sampledObject{
			id:     obj.ID,
			vector: vec,
		}
		if !hasTenant && obj.Properties != nil {
			item.organization, _ = obj.Properties["organization"].(string)
			item.corpusID, _ = obj.Properties["corpusId"].(string)
			item.generationID, _ = obj.Properties["generationId"].(string)
		}
		if modalityProjected && obj.Properties != nil {
			item.modality, _ = obj.Properties[modalityProperty].(string)
		}
		out = append(out, item)
	}
	return out, nil
}

func decodeFP32Vector(raw []byte) []float32 {
	if len(raw) == 0 || len(raw)%4 != 0 {
		return nil
	}
	n := len(raw) / 4
	vec := make([]float32, n)
	for i := range n {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	return vec
}

type centroidAccumulator struct {
	dim        int
	total      int
	overallSum []float64
	modSums    map[string][]float64
	modCounts  map[string]int
}

func newCentroidAccumulator() *centroidAccumulator {
	return &centroidAccumulator{
		modSums:   make(map[string][]float64),
		modCounts: make(map[string]int),
	}
}

func (a *centroidAccumulator) add(vec []float32, modality string) bool {
	if len(vec) == 0 {
		return false
	}
	invNorm, ok := inverseL2Norm(vec)
	if !ok {
		return false
	}
	if a.dim == 0 {
		a.dim = len(vec)
		a.overallSum = make([]float64, a.dim)
	} else if len(vec) != a.dim {
		return false
	}
	a.total++
	for i, v := range vec {
		a.overallSum[i] += float64(v) * invNorm
	}
	if modality != "" {
		ms := a.modSums[modality]
		if ms == nil {
			ms = make([]float64, a.dim)
			a.modSums[modality] = ms
		}
		a.modCounts[modality]++
		for i, v := range vec {
			ms[i] += float64(v) * invNorm
		}
	}
	return true
}

func (a *centroidAccumulator) build() *corpusCentroids {
	if a.total == 0 || a.dim == 0 {
		return nil
	}
	overall := make([]float32, a.dim)
	invTotal := 1.0 / float64(a.total)
	for i, sum := range a.overallSum {
		overall[i] = float32(sum * invTotal)
	}
	var byMod map[string]modalityCentroid
	if len(a.modCounts) > 0 {
		byMod = make(map[string]modalityCentroid, len(a.modCounts))
		for mod, count := range a.modCounts {
			if count == 0 {
				continue
			}
			sums := a.modSums[mod]
			mean := make([]float32, a.dim)
			invCount := 1.0 / float64(count)
			for i, sum := range sums {
				mean[i] = float32(sum * invCount)
			}
			byMod[mod] = modalityCentroid{mean: mean, count: count}
		}
	}
	return &corpusCentroids{
		overall:    overall,
		count:      a.total,
		byModality: byMod,
	}
}

func inverseL2Norm(vec []float32) (float64, bool) {
	var sum float64
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		sum += f * f
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, false
	}
	return 1.0 / math.Sqrt(sum), true
}

func dotProduct(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}
