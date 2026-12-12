package download

import (
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

// A quote known only by its ID (#412) must not replace a stored snapshot of
// the same post; it is still stored when nothing was there before.
func TestBareOriginReferenceNeverSupersedesStoredSnapshot(t *testing.T) {
	t.Parallel()
	const (
		rawID    = "1909700000000000401"
		partID   = "1909700000000000402"
		quotedID = "1909700000000000403"
	)
	stored := &library.ItemOrigin{
		Site: "x", ID: quotedID, CanonicalURL: "https://x.com/quoted_author/status/" + quotedID,
		Author: library.ItemAuthor{Site: "x", UID: "9403", UniqueID: "quoted_author", Name: "Quoted"},
		Text:   "archived quoted text", PubTs: 1_700_000_000,
	}
	ref := &PlannedOrigin{
		Site: site.X, ID: quotedID, CanonicalURL: "https://x.com/quoted_author/status/" + quotedID, AuthorUniqueID: "quoted_author",
	}
	plan := WorkDownloadPlan{
		Site: site.X, TargetID: rawID, Desc: "root",
		Thread: []PlannedThreadPart{
			{ID: rawID, Text: "root"},
			{ID: partID, Text: "second part", Origin: ref},
		},
	}
	previous := library.ItemMetadata{Site: "x", RawID: rawID, Thread: []library.ItemThreadPart{
		{ID: rawID, Text: "root"},
		{ID: partID, Text: "second part", Origin: stored},
	}}

	for _, tc := range []struct {
		name       string
		isConflict bool
	}{{"automatic re-cache", false}, {"conflict replace", true}} {
		_, parts := buildXTextAndThread(rawID, plan, previous, tc.isConflict, false)
		if len(parts) != 2 || parts[1].Origin == nil || parts[1].Origin.Text != "archived quoted text" || parts[1].Origin.Author.UID != "9403" {
			t.Fatalf("%s: thread part origin = %+v, want the stored snapshot kept", tc.name, parts)
		}
	}

	_, forced := buildXTextAndThread(rawID, plan, previous, false, true)
	if o := forced[1].Origin; o == nil || o.Text != "" || o.ID != quotedID {
		t.Fatalf("forced overwrite: origin = %+v, want the reference", o)
	}

	_, fresh := buildXTextAndThread(rawID, plan, library.ItemMetadata{Site: "x", RawID: rawID}, false, false)
	if o := fresh[1].Origin; o == nil || o.Unavailable || o.ID != quotedID || o.Author.UniqueID != "quoted_author" {
		t.Fatalf("first cache: origin = %+v, want the reference stored", o)
	}

	other := *ref
	other.ID = "1909700000000000404"
	otherPlan := plan
	otherPlan.Thread = []PlannedThreadPart{plan.Thread[0], {ID: partID, Text: "second part", Origin: &other}}
	_, moved := buildXTextAndThread(rawID, otherPlan, previous, false, false)
	if o := moved[1].Origin; o == nil || o.ID != other.ID {
		t.Fatalf("reference to another post: origin = %+v, want the new reference", o)
	}

	// Depth-1 nested origin of the outer origin follows the same rule.
	candidate := &library.ItemOrigin{
		Site: "x", ID: "1909700000000000405", Author: library.ItemAuthor{UID: "9405"}, Text: "outer quote",
		Origin: &library.ItemOrigin{Site: "x", ID: quotedID, CanonicalURL: ref.CanonicalURL, Author: library.ItemAuthor{UniqueID: "quoted_author"}},
	}
	prevOuter := &library.ItemOrigin{Site: "x", ID: "1909700000000000405", Author: library.ItemAuthor{UID: "9405"}, Text: "outer quote", Origin: stored}
	got, _ := preserveValidOriginSnapshot(candidate, prevOuter, false, false, 0)
	if got == nil || got.Origin == nil || got.Origin.Text != "archived quoted text" {
		t.Fatalf("nested origin = %+v, want the stored snapshot kept", got)
	}
}
