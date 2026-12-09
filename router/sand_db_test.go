package router

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/internal/testdb"
	"gorm.io/gorm"
)

// Use the same per-test database or schema isolation as the asset suite.
func openSandRouteDB(t *testing.T) *gorm.DB {
	t.Helper()
	return setupChannelRouteTestDB(t, testdb.AssetOpener(t, "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared")())
}
