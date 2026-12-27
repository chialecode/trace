package subscription

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

func findPreset(presets []TrackingPreset, id string) (TrackingPreset, bool) {
	for _, p := range presets {
		if p.ID == id {
			return p, true
		}
	}
	return TrackingPreset{}, false
}

func validatePresets(presets []TrackingPreset) error {
	names := map[string]bool{}
	ids := map[string]bool{}
	for _, p := range trackingPresetCatalog {
		names[p.Name] = true
	}
	for i, p := range presets {
		name := strings.TrimSpace(p.Name)
		if name == "" || utf8.RuneCountInString(name) > 32 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return errors.New("标签名称应为 1 到 32 个可见字符")
		}
		if !strings.HasPrefix(p.ID, "user-") || ids[p.ID] || names[strings.ToLower(name)] {
			return errors.New("标签名称或标识重复")
		}
		tags, err := ValidateTags(p.Tags)
		if err != nil {
			return err
		}
		names[strings.ToLower(name)] = true
		ids[p.ID] = true
		presets[i] = TrackingPreset{ID: p.ID, Name: name, Tags: tags, Description: TagsSummary(tags)}
	}
	return nil
}

func (m *Manager) TrackingPresets() []TrackingPreset {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := AllTrackingPresets()
	for _, p := range m.presets {
		p.Tags = slices.Clone(p.Tags)
		out = append(out, p)
	}
	return out
}

// A binding is explicit: two labels can have identical capabilities. Editing
// a label updates only its members. Detaching preserves the effective rules.
func (m *Manager) SavePreset(p TrackingPreset, remove bool) (resultErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := slices.Clone(m.presets)
	if p.ID == "" && !remove {
		var id [12]byte
		rand.Read(id[:])
		p.ID = "user-" + hex.EncodeToString(id[:])
		next = append(next, p)
	} else {
		i := slices.IndexFunc(next, func(old TrackingPreset) bool { return old.ID == p.ID })
		if i < 0 {
			return ErrPresetNotFound
		}
		if remove {
			next = slices.Delete(next, i, i+1)
		} else {
			next[i] = p
		}
	}
	if err := validatePresets(next); err != nil {
		return err
	}
	before, err := m.listSubsOnlyLocked()
	if err != nil {
		return err
	}
	previous := m.presets
	defer func() {
		if resultErr != nil {
			m.presets = previous
			resultErr = errors.Join(resultErr, m.restoreSubscriptionViewLocked(before))
		}
	}()
	m.presets = next
	for _, sub := range before {
		if sub.Rules.PresetID != p.ID {
			continue
		}
		if remove {
			sub.Rules.PresetID = ""
		} else {
			if slices.Equal(sub.Tags, NormalizeTags(p.Tags)) {
				continue
			}
			m.applyTagsLocked(&sub, p.Tags)
			sub.Rules.PresetID = p.ID
		}
		if err := m.upsertRowLocked(sub); err != nil {
			return err
		}
	}
	return m.writeSubscriptionsToDiskLocked()
}

func (m *Manager) checkBindingLocked(rules SubRules) error {
	if rules.PresetID == "" {
		return nil
	}
	p, ok := findPreset(m.presets, rules.PresetID)
	if !ok || !slices.Equal(p.Tags, SubRulesToTags(rules)) {
		return errors.New("标签已变更，请重新选择")
	}
	return nil
}
