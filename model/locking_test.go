package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/utils/tests"
)

type namedLockDialector struct {
	tests.DummyDialector
	name string
}

func (d namedLockDialector) Name() string { return d.name }

// lockForUpdate must emit FOR UPDATE on databases that support it and skip
// it on SQLite, where the syntax does not exist.
//
// The dummy dialector is used because SQLite drivers strip locking clauses
// from the generated SQL, which would mask what the helper itself does.
func TestLockForUpdateEmitsRowLock(t *testing.T) {
	for _, dialect := range []string{common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL, common.DatabaseTypeSQLite} {
		db, err := gorm.Open(namedLockDialector{name: dialect}, &gorm.Config{DryRun: true})
		require.NoError(t, err)
		var rows []Redemption
		sql := lockForUpdate(db).Where("id = ?", 1).Find(&rows).Statement.SQL.String()
		if dialect == common.DatabaseTypeSQLite {
			assert.NotContains(t, sql, "FOR UPDATE")
		} else {
			assert.Contains(t, sql, "FOR UPDATE")
		}
	}
}
