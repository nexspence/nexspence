package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// A trigger for a component already waiting in the automatic queue is
// dropped — the scan still to come reads the component as it is by then — and
// once the worker picks it up, a new trigger queues a new scan (#542: a rule
// waiting for a scan re-asks for it on every re-check).
func TestScanService_TriggerAsyncSkipsQueuedDuplicates(t *testing.T) {
	s := NewScanService(nil, "")
	s.TriggerAsync("a")
	s.TriggerAsync("a")
	s.TriggerAsync("b")
	if got := len(s.queue); got != 2 {
		t.Fatalf("queued %d, want a and b once each", got)
	}
	id := <-s.queue
	s.dequeued(id)
	s.TriggerAsync(id)
	if got := len(s.queue); got != 2 {
		t.Fatalf("queued %d after the pick-up, want the re-trigger queued", got)
	}
}

func TestScanService_CoversFormat(t *testing.T) {
	s := NewScanService(nil, "") // Trivy not enabled
	ctx := context.Background()
	if ok, why := s.CoversFormat(ctx, "maven2"); !ok || why != "" {
		t.Fatalf("maven2 = %v, %q", ok, why)
	}
	if ok, why := s.CoversFormat(ctx, "raw"); ok || why != "no scanner covers raw components" {
		t.Fatalf("raw = %v, %q", ok, why)
	}
	if ok, why := s.CoversFormat(ctx, "docker"); ok || why == "" {
		t.Fatalf("docker without Trivy = %v, %q", ok, why)
	}
}

// CoversFormat lets auto-promotion wait for a scan, so Scan must accept every
// format it names.
func TestScanService_ScanAcceptsEveryOSVFormat(t *testing.T) {
	ctx := context.Background()
	for _, format := range []string{"maven", "maven2", "npm", "pypi", "cargo", "pub"} {
		require.NotEmpty(t, FormatToEcosystem(format), format)
		comps := testutil.NewComponentRepo()
		comp := &domain.Component{ID: "x", Format: format, Name: "a", Version: "1.0.0"}
		require.NoError(t, comps.Create(ctx, comp))
		s := NewScanService(comps, "")
		// Nothing listens here: the scan is accepted and records the failed query.
		s.OSVClient = &OSVClient{BaseURL: "http://127.0.0.1:1", HTTPClient: http.DefaultClient}
		_, err := s.Scan(ctx, comp.ID, "")
		assert.NoError(t, err, format)
	}
}
