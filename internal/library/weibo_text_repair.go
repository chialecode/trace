package library

import "html"

// RepairEntityText needs a separately parsed version as evidence. One decoding
// pass avoids corrupting posts that intentionally quote HTML entity syntax.
func RepairEntityText(local, reference string) string {
	if local != reference && html.UnescapeString(local) == reference {
		return reference
	}
	return local
}

// RepairWeiboText corrects matching edit versions only. It preserves media and
// revision order, including snapshots no longer available on the source site.
func RepairWeiboText(local, reference ItemMetadata) (ItemMetadata, bool) {
	if local.Site != "weibo" || reference.Site != "weibo" || local.RawID != reference.RawID {
		return local, false
	}
	changed := false
	repair := func(a *string, b string) {
		next := RepairEntityText(*a, b)
		if next != *a {
			*a = next
			changed = true
		}
	}
	if local.EditCount == reference.EditCount && (local.EditTs == 0 || reference.EditTs == 0 || local.EditTs == reference.EditTs) {
		repair(&local.Text, reference.Text)
		repair(&local.Desc, reference.Desc)
		repair(&local.Title, reference.Title)
	}
	local.EditHistory = cloneItemEditHistory(local.EditHistory)
	for i := range local.EditHistory {
		old := &local.EditHistory[i]
		for _, fresh := range reference.EditHistory {
			if old.Version == fresh.Version && (old.EditTs == 0 || fresh.EditTs == 0 || old.EditTs == fresh.EditTs) {
				repair(&old.Text, fresh.Text)
				break
			}
		}
	}
	return local, changed
}
