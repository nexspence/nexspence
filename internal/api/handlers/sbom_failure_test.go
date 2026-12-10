package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/nexspence-oss/nexspence/internal/service"
)

// The status a generation failure gets is decided by what failed, never by
// the text of the message: the caller's own format string is part of that
// text, so a format called "not found" would otherwise be reported as an
// unavailable service.
func TestSBOMFailureStatus_MapsEachServiceFailure(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
	}{
		"unsupported format": {fmt.Errorf("%w %q", service.ErrSBOMUnsupportedFormat, "not found"), http.StatusBadRequest},
		"invalid reference":  {fmt.Errorf("%w: --help", service.ErrSBOMInvalidImageReference), http.StatusBadRequest},
		"disabled":           {service.ErrSBOMDisabled, http.StatusServiceUnavailable},
		"tool missing":       {fmt.Errorf("%w: /no/syft", service.ErrSBOMToolMissing), http.StatusServiceUnavailable},
		"timeout":            {fmt.Errorf("%w after %s", service.ErrSBOMTimeout, "10m"), http.StatusGatewayTimeout},
		"output limit":       {fmt.Errorf("%w: the SBOM output exceeds the configured limit", service.ErrSBOMOutputLimit), http.StatusInternalServerError},
		"tool failure":       {fmt.Errorf("%w: exit status 1", service.ErrSBOMToolFailure), http.StatusInternalServerError},
		"unclassified":       {errors.New("something else went wrong"), http.StatusInternalServerError},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.status, sbomFailureStatus(tc.err),
				"the failure decides the status")
		})
	}
}
