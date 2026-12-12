package deploy_test

import (
	"testing"

	"github.com/nullposters/ciabot/impl/go/deploy"
	"github.com/nullposters/ciabot/impl/go/internal/updater"
)

// The bot checks its own signature against this key, so it must be the real one.
func TestBuiltInKeyParses(t *testing.T) {
	if _, err := updater.ParsePublicKey(deploy.PublicKey); err != nil {
		t.Fatalf("ParsePublicKey(deploy.PublicKey) = %v", err)
	}
}
