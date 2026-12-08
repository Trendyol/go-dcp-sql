package main

import (
	dcpsql "github.com/Trendyol/go-dcp-sql"
	"github.com/Trendyol/go-dcp-sql/couchbase"
	"github.com/Trendyol/go-dcp-sql/sql"
	_ "github.com/lib/pq"
)

func mapper(event couchbase.Event) []sql.Model {
	key := string(event.Key)
	if event.IsMutated {
		u := sql.NewUpsert(
			"public.example_table",
			[]string{"id", "name"},
			[]any{key, string(event.Value)},
			[]string{"id"},
			"name",
		)
		u.Key = key
		u.CreatedAtColumn = "created_at"
		u.UpdatedAtColumn = "updated_at"
		return []sql.Model{u}
	}
	if event.IsDeleted || event.IsExpired {
		d := sql.NewDelete("public.example_table", []string{"id"}, []any{key})
		d.Key = key
		return []sql.Model{d}
	}
	return nil
}

func main() {
	connector, err := dcpsql.NewConnectorBuilder("config.yml").
		SetMapper(mapper).
		Build()
	if err != nil {
		panic(err)
	}

	defer connector.Close()
	connector.Start()
}
