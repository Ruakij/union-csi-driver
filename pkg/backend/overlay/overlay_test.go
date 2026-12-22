package overlay

import (
	"testing"

	"github.com/Ruakij/union-csi-driver/pkg/backend"
)

// The kernel switches redirect_dir on for metacopy, and metacopy for verity.
func TestDeniedRedirectDirIsNotTurnedOnByOtherOptions(t *testing.T) {
	p := backend.NewPolicy(New().Schema(), backend.PolicyConfig{Denylist: []string{"redirect_dir"}})
	for _, option := range []string{"metacopy", "verity"} {
		if got, err := p.Resolve(map[string]string{option: "on"}); err == nil {
			t.Errorf("%s=on passes as %v", option, got)
		}
	}
}
