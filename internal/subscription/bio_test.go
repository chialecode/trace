package subscription

import (
	"path/filepath"
	"testing"
	"time"

	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/testutil"
)

func TestAccountBioVersionsReopen(t *testing.T) {
	dir := t.TempDir()
	open := func() (*Manager, func()) {
		db, _, _, err := storage.OpenSQLite(filepath.Join(dir, "updates.db"))
		testutil.NoError(t, err)
		m, err := NewManagerWithUpdatesDB(db, db, filepath.Join(dir, "subscriptions.json"), nil, nil, nil, settings.Default(dir).Subscription, nil)
		testutil.NoError(t, err)
		return m, func() { db.Close() }
	}
	m, closeDB := open()
	sub, err := m.Create("简介", "", []AccountRef{{Site: "bilibili", UID: "5100004001"}, {Site: "weibo", UID: "5100004001"}}, DefaultSubRules())
	testutil.NoError(t, err)
	for _, text := range []string{"", "第一行\r\n第二行", "第一行\n第二行", "另一版", "第一行\n第二行", ""} {
		testutil.NoError(t, m.RecordBio("bilibili", "5100004001", text, ""))
	}
	testutil.NoError(t, m.RecordBio("weibo", "5100004001", "独立简介", ""))
	closeDB()
	m, closeDB = open()
	defer closeDB()
	for version, want := range []string{"", "第一行\n第二行", "另一版", "第一行\n第二行", ""} {
		row, err := m.Bio(sub.ID, "bilibili", "5100004001", version)
		if err != nil || row.Latest != 4 || row.Text != want || row.ObservedAt == "" {
			t.Fatalf("%d: %+v %v", version, row, err)
		}
	}
	if row, err := m.Bio(sub.ID, "weibo", "5100004001", 0); err != nil || row.Latest != 1 || row.Text != "独立简介" {
		t.Fatalf("site isolation: %+v %v", row, err)
	}
	_, err = m.Unlink(sub.ID, "bilibili", "5100004001")
	testutil.NoError(t, err)
	now := time.Now().Add(31 * 24 * time.Hour)
	m.nowFunc = func() time.Time { return now }
	m.cleanupExpiredUnlinkedAccountsLocked()
	var count int
	testutil.NoError(t, m.updatesDB.QueryRow("SELECT count(*) FROM account_bio WHERE site='bilibili'").Scan(&count))
	if count != 0 {
		t.Fatalf("expired versions retained: %d", count)
	}
}
