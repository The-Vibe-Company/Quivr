package processing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func (d PluginDeriver) segmentAndEmbed(ctx context.Context, org, corpusID string, v content.Version, spaces []string) ([]PluginSegment, bool, error) {
	if !d.descriptor.Paged {
		segments, err := d.Plugin.SegmentAndEmbed(ctx, org, corpusID, v, spaces)
		return segments, false, err
	}
	plugin, ok := d.Plugin.(PagedIngestionPlugin)
	if !ok {
		return nil, false, content.Refused("the ingestion owner declared pages without implementing them")
	}
	store, ok := d.Content.Baseline.(content.IngestionPageStore)
	if !ok {
		return nil, false, errors.New("durable ingestion page storage unavailable")
	}
	inputKey, err := content.IngestionPageInputKey(v, spaces)
	if err != nil {
		return nil, false, err
	}
	// Keep consecutive Parts together for the owner's normal packing recipe.
	// A single text Part retains its existing paged segmentation. Size limits
	// partition work only: oversized items and size refusals still page in full.
	if d.wholeImageItem(v) || wholeItemFits(v, false) {
		_, committed, err := store.IngestionPage(ctx, org, v.ID, d.descriptor.Recipe, inputKey, 0)
		if err != nil {
			return nil, false, err
		}
		if !committed {
			segments, err := d.Plugin.SegmentAndEmbed(ctx, org, corpusID, v, spaces)
			if err == nil {
				return segments, false, nil
			}
			if !wholeItemRefused(err) {
				return nil, false, err
			}
		}
	}
	var out []PluginSegment
	var cursor json.RawMessage
	seen := map[string]bool{}
	for number := 0; ; number++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if seen[string(cursor)] {
			return nil, false, content.Refused("ingestion continuation did not advance")
		}
		seen[string(cursor)] = true
		page, found, err := store.IngestionPage(ctx, org, v.ID, d.descriptor.Recipe, inputKey, number)
		if err != nil {
			return nil, false, err
		}
		if !found {
			result, err := plugin.SegmentAndEmbedPage(ctx, org, corpusID, v, spaces, cursor)
			if err != nil {
				return nil, false, err
			}
			if result.Segments == nil {
				result.Segments = []PluginSegment{}
			}
			encoded, err := json.Marshal(result.Segments)
			if err != nil {
				return nil, false, err
			}
			page, err = store.SaveIngestionPage(ctx, org, v.ID, d.descriptor.Recipe, inputKey, number, content.IngestionPage{Segments: encoded, Next: result.Next})
			if err != nil {
				return nil, false, err
			}
		}
		var segments []PluginSegment
		if err = json.Unmarshal(page.Segments, &segments); err != nil {
			return nil, false, content.ErrArtifactCorrupt
		}
		out = append(out, segments...)
		cursor = page.Next
		if len(cursor) == 0 || string(cursor) == "null" {
			break
		}
	}
	return out, true, nil
}

// wholeItemRefused reports a terminal refusal of a whole-item call that
// paging can still serve: the item exceeds a work bound or the provider's
// input size.
func wholeItemRefused(err error) bool {
	var refusal *plugins.PluginError
	return errors.Is(err, content.ErrIngestionRefused) && errors.As(err, &refusal) && !refusal.Retryable &&
		(refusal.Code == "segmentation_limit" || refusal.Code == "input_size")
}

// wholeItemFits reports whether a Version is sent whole rather than paged.
// With images, the Version has image Blob Parts its owner reads: pages carry
// one text Part and never a Blob Part, so it is sent whole, its caption and
// metadata Parts included, and needs no second text Part.
func wholeItemFits(v content.Version, images bool) bool {
	if len(v.Manifest.Parts) > 64 {
		return false
	}
	textParts, bytes := 0, 0
	for _, part := range v.Manifest.Parts {
		if part.Content.Kind == "text" {
			switch part.Role {
			case "body", "title", "context":
			case "caption", "metadata":
				if !images {
					return false
				}
			default:
				// Preserve full-text paging for roles outside the normal body
				// packing recipe, rather than silently dropping their text.
				return false
			}
			textParts++
			bytes += len(part.Content.Text)
			if bytes > 256<<10 {
				return false
			}
		}
	}
	return textParts > 1 || images
}

// wholeImageItem reports whether a paged owner reads v's image Blob Parts and
// v fits one whole-item call with them.
func (d PluginDeriver) wholeImageItem(v content.Version) bool {
	return d.descriptor.Images && hasImageBlob(v) && wholeItemFits(v, true)
}

// hasImageBlob reports whether a Version has an image Blob Part.
func hasImageBlob(v content.Version) bool {
	for _, part := range v.Manifest.Parts {
		if part.Content.Kind == "blob" && strings.HasPrefix(part.Content.MediaType, "image/") {
			return true
		}
	}
	return false
}

// completePages runs only after canonical segmentation and every requested
// vector are durable, when pages were read or written during derivation.
func (d PluginDeriver) completePages(ctx context.Context, org string, v content.Version, spaces []string) error {
	if !d.descriptor.Paged {
		return nil
	}
	store, ok := d.Content.Baseline.(content.IngestionPageStore)
	if !ok {
		return errors.New("durable ingestion page storage unavailable")
	}
	key, err := content.IngestionPageInputKey(v, spaces)
	if err != nil {
		return err
	}
	return store.DeleteIngestionPages(ctx, org, v.ID, d.descriptor.Recipe, key)
}

// completeStoredPages retires any committed pages left by a crash after
// canonical artifacts were saved, avoiding a DeleteIngestionPages write
// transaction when no pages exist for this input.
func (d PluginDeriver) completeStoredPages(ctx context.Context, org string, v content.Version, spaces []string) error {
	if !d.descriptor.Paged {
		return nil
	}
	if content.PrefetchedNoIngestionPages(ctx, org, v.ID, d.descriptor.Recipe) {
		return nil
	}
	store, ok := d.Content.Baseline.(content.IngestionPageStore)
	if !ok {
		return errors.New("durable ingestion page storage unavailable")
	}
	key, err := content.IngestionPageInputKey(v, spaces)
	if err != nil {
		return err
	}
	_, found, err := store.IngestionPage(ctx, org, v.ID, d.descriptor.Recipe, key, 0)
	if err != nil || !found {
		return err
	}
	return store.DeleteIngestionPages(ctx, org, v.ID, d.descriptor.Recipe, key)
}
