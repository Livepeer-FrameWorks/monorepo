package orchestrator

import (
	"database/sql/driver"
	"encoding/json"
	"maps"
	"time"
)

// hooked runs the hooks of a conditional save. Its error replaces the save,
// which the hook can still apply.
func (c rolloutConnOrch) hooked(save func()) error {
	if before := c.db.beforeSave; before != nil {
		c.db.beforeSave = nil
		before()
	}
	if fail := c.db.failSave; fail != nil {
		return fail(func() {
			c.db.failSave = nil
			save()
		})
	}
	return nil
}

// saveIfUnchanged applies UpdateNodeUpdateProgressIfUnchanged as its query does.
func (c rolloutConnOrch) saveIfUnchanged(args []driver.NamedValue) (driver.Result, error) {
	if err := c.hooked(func() { _, _ = c.saveIfUnchanged(args) }); err != nil {
		return nil, err
	}
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	nodeID, _ := args[5].Value.(string)
	row, found := c.db.progress[nodeID]
	updated, saved := c.db.updated[nodeID]
	if !found || row.target != args[6].Value || row.phase != args[7].Value || !sameComponents(row.expected, args[8].Value) ||
		(saved && !matchesIfGiven(args[9].Value, updated)) || !matchesIfGiven(args[10].Value, row.deadline) {
		return driver.RowsAffected(0), nil
	}
	row.target, _ = args[0].Value.(string)
	row.phase, _ = args[1].Value.(string)
	row.lastError, _ = args[2].Value.(string)
	if args[3].Value != nil {
		row.deadline = args[3].Value
	}
	if expected, ok := args[4].Value.(string); ok {
		row.expected = expected
	}
	c.db.progress[nodeID] = row
	if c.db.updated == nil {
		c.db.updated = map[string]time.Time{}
	}
	c.db.saves++
	c.db.updated[nodeID] = time.Unix(int64(c.db.saves), 0)
	return driver.RowsAffected(1), nil
}

func sameComponents(saved string, given driver.Value) bool {
	var a, b map[string]string
	if saved != "" && json.Unmarshal([]byte(saved), &a) != nil {
		return false
	}
	text, _ := given.(string)
	return json.Unmarshal([]byte(text), &b) == nil && maps.Equal(a, b)
}

func matchesIfGiven(given, saved driver.Value) bool {
	want, ok := given.(time.Time)
	if !ok {
		return true
	}
	have, ok := saved.(time.Time)
	return ok && have.Equal(want)
}

// saveIfMissing applies InsertNodeUpdateProgressIfMissing as its query does.
func (c rolloutConnOrch) saveIfMissing(args []driver.NamedValue) (driver.Result, error) {
	if err := c.hooked(func() { _, _ = c.saveIfMissing(args) }); err != nil {
		return nil, err
	}
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	nodeID, _ := args[0].Value.(string)
	if _, found := c.db.progress[nodeID]; found {
		return driver.RowsAffected(0), nil
	}
	var row rolloutRowOrch
	row.target, _ = args[1].Value.(string)
	row.phase, _ = args[2].Value.(string)
	row.lastError, _ = args[3].Value.(string)
	row.deadline = args[4].Value
	row.expected, _ = args[5].Value.(string)
	c.db.progress[nodeID] = row
	return driver.RowsAffected(1), nil
}
