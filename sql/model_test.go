package sql

import (
	"strings"
	"testing"
)

func TestDialectsAndRawModel(t *testing.T) {
	if d, err := ParseDialect("mysql"); err != nil || d != DialectMySQL {
		t.Fatalf("unexpected ParseDialect: %q %v", d, err)
	}
	if _, err := ParseDialect("invalid"); err == nil {
		t.Fatal("expected error for invalid dialect")
	}
	if DialectPostgres.QuoteIdent("public.orders") != `"public"."orders"` {
		t.Fatal("unexpected postgres quote")
	}
	if DialectMySQL.QuoteIdent("shop.orders") != "`shop`.`orders`" {
		t.Fatal("unexpected mysql quote")
	}
	if DialectSQLServer.QuoteIdent("dbo.orders") != "[dbo].[orders]" {
		t.Fatal("unexpected sqlserver quote")
	}
	if DialectPostgres.Placeholder(3) != "$3" || DialectMySQL.Placeholder(3) != "?" ||
		DialectSQLite.Placeholder(3) != "?" || DialectSQLServer.Placeholder(3) != "@p3" {
		t.Fatal("unexpected placeholder")
	}
	if DialectSQLServer.CurrentTimestamp() != "SYSUTCDATETIME()" || DialectPostgres.CurrentTimestamp() != "CURRENT_TIMESTAMP" {
		t.Fatal("unexpected CurrentTimestamp")
	}
	if DialectSQLServer.DefaultMaxParams() != 2000 {
		t.Fatal("unexpected sqlserver max params")
	}

	var nilRaw *Raw
	if nilRaw.Convert().Query != "" || nilRaw.OrderingKey() != "" {
		t.Fatal("expected empty result for nil Raw")
	}
	raw := &Raw{Query: "SELECT 1", Key: "k1", Args: []any{42}}
	if ea := raw.Convert(); ea.Query != "SELECT 1" || len(ea.Args) != 1 || raw.OrderingKey() != "k1" {
		t.Fatalf("unexpected raw convert: %+v", ea)
	}
}

func TestInsertUpsertUpdateDeleteAcrossDialects(t *testing.T) {
	ins := NewInsert("public.docs", []string{"id", "val"}, []any{"1", "a"})
	ins.Key = "1"
	ins.CreatedAtColumn = "created_at"
	ins.UpdatedAtColumn = "updated_at"
	if ins.OrderingKey() != "public.docs\x001" {
		t.Fatalf("unexpected ordering key: %q", ins.OrderingKey())
	}
	ea := ins.Convert()
	if !strings.Contains(ea.Query, `INSERT INTO "public"."docs" ("id", "val", "created_at", "updated_at") VALUES ($1, $2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`) {
		t.Fatalf("unexpected insert SQL: %s", ea.Query)
	}

	ins2 := NewInsert("public.docs", []string{"id", "val"}, []any{"2", "b"})
	batchIns, err := BuildBatchInsert(DialectMySQL, []*Insert{ins, ins2})
	if err != nil || len(batchIns.Args) != 4 || !strings.Contains(batchIns.Query, "VALUES (?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP), (?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)") {
		t.Fatalf("unexpected mysql batch insert: %v %+v", err, batchIns)
	}

	u1 := NewUpsert("public.docs", []string{"id", "val"}, []any{"1", "v1"}, []string{"id"})
	u1.Key = "1"
	u1.CreatedAtColumn = "created_at"
	u1.UpdatedAtColumn = "updated_at"
	u2 := NewUpsert("public.docs", []string{"id", "val"}, []any{"2", "v2"}, []string{"id"})

	pgUp, err := BuildBatchUpsert(DialectPostgres, []*Upsert{u1, u2})
	if err != nil || !strings.Contains(pgUp.Query, `ON CONFLICT ("id") DO UPDATE SET "val" = EXCLUDED."val", "updated_at" = CURRENT_TIMESTAMP`) {
		t.Fatalf("unexpected pg upsert: %v %+v", err, pgUp)
	}
	myUp, err := BuildBatchUpsert(DialectMySQL, []*Upsert{u1, u2})
	if err != nil || !strings.Contains(myUp.Query, "ON DUPLICATE KEY UPDATE `val` = VALUES(`val`), `updated_at` = CURRENT_TIMESTAMP") {
		t.Fatalf("unexpected mysql upsert: %v %+v", err, myUp)
	}
	msUp, err := BuildBatchUpsert(DialectSQLServer, []*Upsert{u1, u2})
	if err != nil || !strings.Contains(msUp.Query, "MERGE INTO [public].[docs] AS t USING (VALUES (@p1, @p2), (@p3, @p4))") ||
		!strings.Contains(msUp.Query, "SYSUTCDATETIME()") {
		t.Fatalf("unexpected sqlserver merge: %v %+v", err, msUp)
	}

	// Conflict-only columns -> DO NOTHING (postgres) and self-assign (mysql).
	uOnlyKey := NewUpsert("docs", []string{"id"}, []any{"1"}, []string{"id"})
	if ea := uOnlyKey.Convert(); !strings.Contains(ea.Query, "DO NOTHING") {
		t.Fatalf("expected DO NOTHING, got %s", ea.Query)
	}
	if myNoop, err := uOnlyKey.ConvertWithDialect(DialectMySQL); err != nil || !strings.Contains(myNoop.Query, "`id` = `id`") {
		t.Fatalf("expected mysql self-assign, got %v %+v", err, myNoop)
	}

	upd := NewUpdate("public.docs", []string{"val"}, []any{"new"}, []string{"id"}, []any{"1"})
	upd.Key = "1"
	upd.UpdatedAtColumn = "updated_at"
	if ea := upd.Convert(); ea.Query != `UPDATE "public"."docs" SET "val" = $1, "updated_at" = CURRENT_TIMESTAMP WHERE "id" = $2` {
		t.Fatalf("unexpected update SQL: %s", ea.Query)
	}

	del1 := NewDelete("public.docs", []string{"id"}, []any{"1"})
	del1.Key = "1"
	del2 := NewDelete("public.docs", []string{"id"}, []any{"2"})
	if ea := del1.Convert(); ea.Query != `DELETE FROM "public"."docs" WHERE "id" = $1` {
		t.Fatalf("unexpected single delete SQL: %s", ea.Query)
	}
	batchDel, err := BuildBatchDelete(DialectPostgres, []*Delete{del1, del2})
	if err != nil || batchDel.Query != `DELETE FROM "public"."docs" WHERE "id" IN ($1, $2)` {
		t.Fatalf("unexpected batch delete: %v %+v", err, batchDel)
	}

	// Composite key delete: tuple IN for Postgres/MySQL/SQLite, OR predicates for SQL Server.
	cd1 := NewDelete("docs", []string{"tenant", "id"}, []any{"t1", "1"})
	cd2 := NewDelete("docs", []string{"tenant", "id"}, []any{"t1", "2"})
	pgComp, err := BuildBatchDelete(DialectPostgres, []*Delete{cd1, cd2})
	if err != nil || pgComp.Query != `DELETE FROM "docs" WHERE ("tenant", "id") IN (($1, $2), ($3, $4))` {
		t.Fatalf("unexpected pg composite delete: %v %+v", err, pgComp)
	}
	msComp, err := BuildBatchDelete(DialectSQLServer, []*Delete{cd1, cd2})
	if err != nil || msComp.Query != `DELETE FROM [docs] WHERE ([tenant] = @p1 AND [id] = @p2) OR ([tenant] = @p3 AND [id] = @p4)` {
		t.Fatalf("unexpected mssql composite delete: %v %+v", err, msComp)
	}
}

func TestModelValidationAndPanics(t *testing.T) {
	if err := (*Insert)(nil).Validate(); err == nil {
		t.Fatal("expected nil insert error")
	}
	if err := NewInsert("bad;table", []string{"id"}, []any{1}).Validate(); err == nil {
		t.Fatal("expected invalid table error")
	}
	if err := NewInsert("t", []string{"id"}, []any{1, 2}).Validate(); err == nil {
		t.Fatal("expected arity error")
	}
	if err := NewUpsert("t", []string{"id"}, []any{1}, nil).Validate(); err == nil {
		t.Fatal("expected empty conflictColumns error")
	}
	if _, ok := NewUpsert("t", []string{"id"}, []any{1}, []string{"missing"}).ConflictKey(); ok {
		t.Fatal("expected ConflictKey false when conflict col missing")
	}
	if err := NewUpdate("t", []string{"v"}, []any{1}, nil, nil).Validate(); err == nil {
		t.Fatal("expected full-table update rejected")
	}
	if err := NewDelete("t", nil, nil).Validate(); err == nil {
		t.Fatal("expected full-table delete rejected")
	}
	if _, err := BuildBatchInsert(DialectPostgres, nil); err == nil {
		t.Fatal("expected empty batch insert error")
	}
	if _, err := BuildBatchUpsert(DialectPostgres, nil); err == nil {
		t.Fatal("expected empty batch upsert error")
	}
	if _, err := BuildBatchDelete(DialectPostgres, nil); err == nil {
		t.Fatal("expected empty batch delete error")
	}
	for _, fn := range []func(){
		func() { (*Insert)(nil).Convert() },
		func() { (*Upsert)(nil).Convert() },
		func() { (*Update)(nil).Convert() },
		func() { (*Delete)(nil).Convert() },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic from Convert on invalid model")
				}
			}()
			fn()
		}()
	}
}
