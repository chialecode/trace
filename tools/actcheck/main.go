// Command actcheck is the CLI harness for authorized, quota-gated real-site
// checks (docs/dev-rules/workflow.md#site-requests). Every request passes a
// persistent internal/sitecheck quota ledger and a fail-closed category
// allowlist before transmission; risk control, rate limits, auth expiry, or a
// challenge stop the run immediately. Receipts hold categories, counts, sizes,
// and structural metadata only: no Cookie, signed URL, or account data.
//
// Completed historical one-off probes (act006..act030) have been retired
// (archived in Git history; desensitized receipts in artifacts/site-check/ and
// conclusions in docs/research/*.md). Register new future-site ACT probes in
// registeredActs below.
package main

import (
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const maxAuthorizedRecordDuration = 30 * time.Second

// actHandler executes one authorized real-site check probe.
type actHandler func(root, out string, recordFor time.Duration) error

// registeredActs holds active real-site check handlers keyed by lowercase ACT ID.
// Completed historical probes (act006..act030) are retired; future new-site ACT
// authorizations register their bounded probe handler here.
var registeredActs = map[string]actHandler{}

func dispatchAct(actID, root, out string, recordFor time.Duration, handlers map[string]actHandler) error {
	actID = strings.TrimSpace(actID)
	if actID == "" {
		return errors.New("authorization id (-act) is required")
	}
	if recordFor > maxAuthorizedRecordDuration {
		return fmt.Errorf("recording longer than the authorized %s", maxAuthorizedRecordDuration)
	}
	handler, ok := handlers[actID]
	if !ok || handler == nil {
		return fmt.Errorf("unknown or retired authorization %q (historical probes act006..act030 are retired; register a new handler per docs/dev-rules/workflow.md#site-requests)", actID)
	}
	if strings.TrimSpace(out) == "" {
		out = filepath.Join("artifacts", "site-check", actID+".json")
	}
	return handler(root, out, recordFor)
}

func main() {
	root := flag.String("root", ".", "repository root")
	act := flag.String("act", "", "authorization id (ledger and limits)")
	out := flag.String("out", "", "receipt path (default artifacts/site-check/<act>.json)")
	recordFor := flag.Duration("record", 20*time.Second, "live recording length (<= 30s)")
	flag.Parse()

	if err := dispatchAct(*act, *root, *out, *recordFor, registeredActs); err != nil {
		fatal(err.Error())
	}
}
