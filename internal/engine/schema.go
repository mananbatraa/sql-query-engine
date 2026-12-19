package engine

import "github.com/mananbatraa/sql-query-engine/internal/sql"

// TableInfo describes a table for shells and tools.
type TableInfo struct {
	Name    string
	DDL     string   // CREATE TABLE statement
	Indexes []string // CREATE INDEX statements for explicit indexes
	Rows    int64    // row count from the last ANALYZE, -1 if never analyzed
}

// Schema lists tables with their definitions. It reads the catalog without
// taking locks, so it is meant for single-session tools like the shell.
func (db *DB) Schema() []TableInfo {
	cat := db.catalog()
	var out []TableInfo
	for _, t := range cat.Tables() {
		ct := &sql.CreateTable{Name: t.Name}
		for i, c := range t.Columns {
			cd := sql.ColumnDef{Name: c.Name, Type: c.Type, NotNull: c.NotNull}
			if len(t.PrimaryKey) == 1 && t.PrimaryKey[0] == i {
				cd.PrimaryKey = true
				cd.NotNull = false
			}
			if c.Default != "" {
				if e, err := sql.ParseExpr(c.Default); err == nil {
					cd.Default = e
				}
			}
			ct.Columns = append(ct.Columns, cd)
		}
		if len(t.PrimaryKey) > 1 {
			for _, c := range t.PrimaryKey {
				ct.PrimaryKey = append(ct.PrimaryKey, t.Columns[c].Name)
			}
		}
		info := TableInfo{Name: t.Name, Rows: -1}
		for _, ix := range cat.TableIndexes(t.Name) {
			if ix.Implicit {
				if len(ix.Columns) == 1 && (len(t.PrimaryKey) != 1 || t.PrimaryKey[0] != ix.Columns[0]) {
					ct.Columns[ix.Columns[0]].Unique = true
				}
				continue
			}
			ci := &sql.CreateIndex{Name: ix.Name, Table: t.Name, Unique: ix.Unique}
			for _, c := range ix.Columns {
				ci.Columns = append(ci.Columns, t.Columns[c].Name)
			}
			info.Indexes = append(info.Indexes, ci.String())
		}
		info.DDL = ct.String()
		if st := cat.Stats(t.Name); st != nil {
			info.Rows = st.Rows
		}
		out = append(out, info)
	}
	return out
}
