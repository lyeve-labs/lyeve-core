package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/tenant"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/internal/testhost"
	"github.com/lyeve-labs/lyeve-core/internal/testsupply/schemaengine"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// schemaContentFixture is a set of schemas applied through a supplied schema
// engine, and the content handler that serves their tables, on one dialect.
type schemaContentFixture struct {
	ctx     context.Context
	content *ContentHandler
	eng     *schemaengine.Engine
	rules   *fixtureRules
	pool    db.DB
}

// fixtureRules are the content rules the fixture's handler applies. The
// reference engine under them checks required fields and nothing else, so a
// test here reads what the kernel does with the rules' answer, never what a
// rule means. Two things are canned on top of it: the defaults the fixture
// schemas declare, filled into a create that leaves them out so a test can
// post without them, and a refusal of any field named in refuse.
type fixtureRules struct {
	eng    *schemaengine.Engine
	refuse map[string]core.SchemaValidationError

	// unshapeable names the fields the fixture's shaper refuses.
	unshapeable map[string]core.SchemaValidationError
}

// ShapeValues is the fixture store's shaper. It stores what it is sent, so a
// test here reads what the kernel does with a rich text value rather than what
// cleaning one means, and refuses any field named in unshapeable.
func (f *fixtureRules) ShapeValues(_ context.Context, _ *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	var out []core.SchemaValidationError
	for field, failure := range f.unshapeable {
		if _, ok := data[field]; ok {
			out = append(out, failure)
		}
	}
	return data, out, nil
}

// fixtureDefaults are the defaults contentDefaultSchemas declare.
var fixtureDefaults = map[string]map[string]any{
	"notes":            {"status": "open"},
	"survey_responses": {"status": "new"},
	"surveys":          {"active": true},
}

func (f *fixtureRules) PrepareCreate(ctx context.Context, sc *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	for k, v := range fixtureDefaults[sc.Name] {
		if _, sent := data[k]; !sent {
			data[k] = v
		}
	}
	if errs := f.refused(data); len(errs) > 0 {
		return data, errs, nil
	}
	return f.eng.PrepareCreate(ctx, sc, data)
}

func (f *fixtureRules) ValidatePatch(ctx context.Context, sc *core.Schema, patch, current map[string]any) ([]core.SchemaValidationError, error) {
	if errs := f.refused(patch); len(errs) > 0 {
		return errs, nil
	}
	return f.eng.ValidatePatch(ctx, sc, patch, current)
}

func (f *fixtureRules) refused(data map[string]any) []core.SchemaValidationError {
	var out []core.SchemaValidationError
	for field, failure := range f.refuse {
		if _, ok := data[field]; ok {
			out = append(out, failure)
		}
	}
	return out
}

// contentDefaultSchemas are the content models the tests below post, spelled
// as the bodies POST /api/admin/schemas accepts: a required field with a
// default, a boolean with a default and a relation between two schemas.
var contentDefaultSchemas = map[string][]string{
	"ledgers": {`{
		"name": "ledgers",
		"display_name": "Ledgers",
		"fields": [
			{"name": "ref_no", "field_type": "integer"},
			{"name": "amount", "field_type": "decimal", "precision": 10, "scale": 2},
			{"name": "rate", "field_type": "number"},
			{"name": "meta", "field_type": "json"}
		]
	}`},
	"categorized": {`{
		"name": "categories",
		"display_name": "Categories",
		"fields": [{"name": "name", "field_type": "text", "required": true}]
	}`, `{
		"name": "posts",
		"display_name": "Posts",
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "category", "field_type": "relation", "relation_to": "categories", "relation_type": "belongs_to"}
		]
	}`},
	// Optional fields an empty string has to clear, beside one it does not.
	"contacts": {`{
		"name": "contacts",
		"display_name": "Contacts",
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "email", "field_type": "email", "unique": true},
			{"name": "code", "field_type": "text", "unique": true},
			{"name": "alias", "field_type": "slug", "unique": true},
			{"name": "backup_email", "field_type": "email"},
			{"name": "site", "field_type": "url"},
			{"name": "external_id", "field_type": "uid"},
			{"name": "starts_on", "field_type": "date"},
			{"name": "starts_at", "field_type": "datetime"},
			{"name": "notes", "field_type": "text"}
		]
	}`},
	// A field of each type a list sorts and bounds, and one a mask can hide.
	"fixtures": {`{
		"name": "fixtures",
		"display_name": "Fixtures",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text"},
			{"name": "score", "field_type": "number"},
			{"name": "rank", "field_type": "integer"},
			{"name": "price", "field_type": "decimal", "precision": 10, "scale": 2},
			{"name": "day", "field_type": "date"},
			{"name": "at", "field_type": "datetime"},
			{"name": "seed", "field_type": "integer"}
		]
	}`},
	// A field of each type a list filter puts an operator on, a field a mask
	// can hide, drafts and deletion.
	"operators": {`{
		"name": "op_owners",
		"display_name": "Owners",
		"fields": [{"name": "name", "field_type": "text"}]
	}`, `{
		"name": "op_items",
		"display_name": "Items",
		"with_created_at": true,
		"with_updated_at": true,
		"with_draft_publish": true,
		"with_soft_delete": true,
		"fields": [
			{"name": "title", "field_type": "text"},
			{"name": "notes", "field_type": "rich_text"},
			{"name": "mail", "field_type": "email"},
			{"name": "link", "field_type": "url"},
			{"name": "code", "field_type": "uid"},
			{"name": "score", "field_type": "number"},
			{"name": "rank", "field_type": "integer"},
			{"name": "price", "field_type": "decimal", "precision": 10, "scale": 2},
			{"name": "live", "field_type": "boolean"},
			{"name": "day", "field_type": "date"},
			{"name": "at", "field_type": "datetime"},
			{"name": "owner", "field_type": "relation", "relation_to": "op_owners", "relation_type": "belongs_to"},
			{"name": "photo", "field_type": "media"},
			{"name": "meta", "field_type": "json"},
			{"name": "secret", "field_type": "text"}
		]
	}`},
	"rich_text": {`{
		"name": "rt_posts",
		"display_name": "Posts",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text"},
			{"name": "body", "field_type": "rich_text"},
			{"name": "doc", "field_type": "rich_text", "format": "document"}
		]
	}`},
	"drafts": {`{
		"name": "drafts",
		"display_name": "Drafts",
		"with_created_at": true,
		"with_updated_at": true,
		"with_draft_publish": true,
		"with_soft_delete": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true}
		]
	}`},
	"notes": {`{
		"name": "notes",
		"display_name": "Notes",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true, "indexed": true},
			{"name": "body", "field_type": "text", "required": true},
			{"name": "status", "field_type": "text", "required": true, "indexed": true, "default": "open",
			 "validation": [{"rule": "enum", "params": {"values": ["open", "closed"]}}]}
		]
	}`},
	// A field an entry sets once and keeps.
	"codes": {`{
		"name": "codes",
		"display_name": "Codes",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "sku", "field_type": "text", "read_only": true}
		]
	}`},
	"surveys": {`{
		"name": "surveys",
		"display_name": "Surveys",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "slug", "field_type": "text", "required": true, "unique": true},
			{"name": "questions", "field_type": "json", "required": true},
			{"name": "active", "field_type": "boolean", "default": true}
		]
	}`, `{
		"name": "survey_responses",
		"display_name": "Survey responses",
		"with_created_at": true,
		"fields": [
			{"name": "survey", "field_type": "relation", "relation_to": "surveys", "relation_type": "belongs_to", "required": true},
			{"name": "data", "field_type": "json", "required": true},
			{"name": "status", "field_type": "text", "required": true, "indexed": true, "default": "new",
			 "validation": [{"rule": "enum", "params": {"values": ["new", "done"]}}]}
		]
	}`},
	// Two belongs_to hops, staff to offices to regions, for population that
	// reaches a schema the request never named.
	"chain": {`{
		"name": "regions",
		"display_name": "Regions",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "secret", "field_type": "text"}
		]
	}`, `{
		"name": "offices",
		"display_name": "Offices",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "internal", "field_type": "text"},
			{"name": "region", "field_type": "relation", "relation_to": "regions", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "staff",
		"display_name": "Staff",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "office", "field_type": "relation", "relation_to": "offices", "relation_type": "belongs_to"}
		]
	}`},
	// A many_to_many relation, for the relation routes. labels carries a
	// field the API key tests mask.
	"articles": {`{
		"name": "labels",
		"display_name": "Labels",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "secret", "field_type": "text"}
		]
	}`, `{
		"name": "articles",
		"display_name": "Articles",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "internal", "field_type": "text"},
			{"name": "tags", "field_type": "relation", "relation_to": "labels", "relation_type": "many_to_many"}
		]
	}`},
	// Two belongs_to relations into one schema, one stored in the default
	// column and one in a column its definition names, for the field mask.
	"bylines": {`{
		"name": "writers",
		"display_name": "Writers",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [{"name": "name", "field_type": "text", "required": true}]
	}`, `{
		"name": "pieces",
		"display_name": "Pieces",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "author", "field_type": "relation", "relation_to": "writers", "relation_type": "belongs_to"},
			{"name": "reviewer", "field_type": "relation", "relation_to": "writers", "relation_type": "belongs_to", "relation_fk_name": "checked_by"}
		]
	}`},
	// A schema that starts without draft and publish, for a test that
	// switches the mode on while a stream is open.
	"posts": {`{
		"name": "posts",
		"display_name": "Posts",
		"with_created_at": true,
		"with_updated_at": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true}
		]
	}`},
	// A parent with a has_many and a many_to_many into two types with soft
	// delete. books carries the belongs_to back to shelves that the has_many
	// reads, and pages is applied first so the pivot can reference it.
	"shelves": {`{
		"name": "pages",
		"display_name": "Pages",
		"with_soft_delete": true,
		"fields": [{"name": "title", "field_type": "text", "required": true}]
	}`, `{
		"name": "shelves",
		"display_name": "Shelves",
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "books", "field_type": "relation", "relation_to": "books", "relation_type": "has_many"},
			{"name": "pages", "field_type": "relation", "relation_to": "pages", "relation_type": "many_to_many"}
		]
	}`, `{
		"name": "books",
		"display_name": "Books",
		"with_soft_delete": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "shelves", "field_type": "relation", "relation_to": "shelves", "relation_type": "belongs_to"}
		]
	}`},
	// The inverse relation kinds, one field for each row of the key rule:
	// one belongs_to back, a named key among two, two with no name, a named
	// key that is no belongs_to back, a column named for the source type, and
	// nothing to read.
	// A has_one into a type with draft and publish: a person's profile is
	// the newest profile pointing back that the caller may read.
	"profiles": {`{
		"name": "pf_people",
		"display_name": "People",
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "profile", "field_type": "relation", "relation_to": "pf_profiles", "relation_type": "has_one"}
		]
	}`, `{
		"name": "pf_profiles",
		"display_name": "Profiles",
		"with_draft_publish": true,
		"fields": [
			{"name": "bio", "field_type": "text", "required": true},
			{"name": "person", "field_type": "relation", "relation_to": "pf_people", "relation_type": "belongs_to"}
		]
	}`},
	"inverse": {`{
		"name": "iv_posts",
		"display_name": "Posts",
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "comments", "field_type": "relation", "relation_to": "iv_comments", "relation_type": "has_many"},
			{"name": "lead", "field_type": "relation", "relation_to": "iv_comments", "relation_type": "has_one"},
			{"name": "replies", "field_type": "relation", "relation_to": "iv_replies", "relation_type": "has_many", "relation_fk_name": "reply_to_id"},
			{"name": "ambiguous", "field_type": "relation", "relation_to": "iv_replies", "relation_type": "has_many"},
			{"name": "wrongkey", "field_type": "relation", "relation_to": "iv_comments", "relation_type": "has_many", "relation_fk_name": "author_id"},
			{"name": "legacy", "field_type": "relation", "relation_to": "iv_legacy", "relation_type": "has_many"},
			{"name": "orphans", "field_type": "relation", "relation_to": "iv_orphans", "relation_type": "has_many"},
			{"name": "lone", "field_type": "relation", "relation_to": "iv_orphans", "relation_type": "has_one"}
		]
	}`, `{
		"name": "iv_comments",
		"display_name": "Comments",
		"fields": [
			{"name": "body", "field_type": "text", "required": true},
			{"name": "post", "field_type": "relation", "relation_to": "iv_posts", "relation_type": "belongs_to"},
			{"name": "author_id", "field_type": "text"}
		]
	}`, `{
		"name": "iv_replies",
		"display_name": "Replies",
		"fields": [
			{"name": "body", "field_type": "text", "required": true},
			{"name": "post", "field_type": "relation", "relation_to": "iv_posts", "relation_type": "belongs_to"},
			{"name": "reply_to", "field_type": "relation", "relation_to": "iv_posts", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "iv_legacy",
		"display_name": "Legacy",
		"fields": [
			{"name": "body", "field_type": "text", "required": true},
			{"name": "iv_posts_id", "field_type": "text"}
		]
	}`, `{
		"name": "iv_orphans",
		"display_name": "Orphans",
		"fields": [{"name": "body", "field_type": "text", "required": true}]
	}`},
	// The public delivery routes: a marked type with a private field, a
	// localized field, typed fields, a relation into another marked type and
	// into an unmarked one, and a many_to_many. dl_tags is marked and has no
	// draft and publish.
	"delivery": {`{
		"name": "dl_tags",
		"display_name": "Tags",
		"public_delivery": true,
		"fields": [{"name": "label", "field_type": "text", "required": true}]
	}`, `{
		"name": "dl_people",
		"display_name": "People",
		"with_draft_publish": true,
		"public_delivery": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "email", "field_type": "text", "private": true},
			{"name": "badge", "field_type": "relation", "relation_to": "dl_tags", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "dl_vaults",
		"display_name": "Vaults",
		"fields": [{"name": "code", "field_type": "text", "required": true}]
	}`, `{
		"name": "dl_posts",
		"display_name": "Posts",
		"with_created_at": true,
		"with_updated_at": true,
		"with_draft_publish": true,
		"with_soft_delete": true,
		"public_delivery": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true, "indexed": true},
			{"name": "body", "field_type": "text", "localized": true},
			{"name": "secret", "field_type": "text", "private": true},
			{"name": "tally", "field_type": "integer", "private": true},
			{"name": "author", "field_type": "relation", "relation_to": "dl_people", "relation_type": "belongs_to"},
			{"name": "vault", "field_type": "relation", "relation_to": "dl_vaults", "relation_type": "belongs_to"},
			{"name": "tags", "field_type": "relation", "relation_to": "dl_tags", "relation_type": "many_to_many"},
			{"name": "rank", "field_type": "integer"},
			{"name": "price", "field_type": "decimal", "precision": 10, "scale": 2},
			{"name": "featured", "field_type": "boolean"},
			{"name": "day", "field_type": "date"},
			{"name": "at", "field_type": "datetime"},
			{"name": "extra", "field_type": "json"}
		]
	}`},
	// The types a list filter path crosses: a belongs_to chain posts,
	// authors, companies, countries, a many_to_many to tags, a has_many and
	// a has_one to comments, a has_many with no key back, and a
	// many_to_many from posts to posts. Authors have draft and publish and
	// a trash.
	"related": {`{
		"name": "rf_countries",
		"display_name": "Countries",
		"fields": [{"name": "name", "field_type": "text", "required": true}]
	}`, `{
		"name": "rf_companies",
		"display_name": "Companies",
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "country", "field_type": "relation", "relation_to": "rf_countries", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "rf_authors",
		"display_name": "Authors",
		"with_draft_publish": true,
		"with_soft_delete": true,
		"fields": [
			{"name": "name", "field_type": "text", "required": true},
			{"name": "secret", "field_type": "text"},
			{"name": "company", "field_type": "relation", "relation_to": "rf_companies", "relation_type": "belongs_to"}
		]
	}`, `{
		"name": "rf_tags",
		"display_name": "Tags",
		"fields": [{"name": "slug", "field_type": "text", "required": true}]
	}`, `{
		"name": "rf_posts",
		"display_name": "Posts",
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "author", "field_type": "relation", "relation_to": "rf_authors", "relation_type": "belongs_to"},
			{"name": "tags", "field_type": "relation", "relation_to": "rf_tags", "relation_type": "many_to_many"},
			{"name": "comments", "field_type": "relation", "relation_to": "rf_comments", "relation_type": "has_many"},
			{"name": "lead", "field_type": "relation", "relation_to": "rf_comments", "relation_type": "has_one"},
			{"name": "sources", "field_type": "relation", "relation_to": "rf_companies", "relation_type": "has_many"},
			{"name": "related", "field_type": "relation", "relation_to": "rf_posts", "relation_type": "many_to_many"}
		]
	}`, `{
		"name": "rf_comments",
		"display_name": "Comments",
		"fields": [
			{"name": "body", "field_type": "text", "required": true},
			{"name": "rating", "field_type": "integer"},
			{"name": "post", "field_type": "relation", "relation_to": "rf_posts", "relation_type": "belongs_to"}
		]
	}`},
	// Three schemas with draft and publish, linked by a belongs_to and a
	// many_to_many, for the reads that follow a relation.
	"essays": {`{
		"name": "authors",
		"display_name": "Authors",
		"with_draft_publish": true,
		"fields": [{"name": "name", "field_type": "text", "required": true}]
	}`, `{
		"name": "topics",
		"display_name": "Topics",
		"with_draft_publish": true,
		"fields": [{"name": "name", "field_type": "text", "required": true}]
	}`, `{
		"name": "essays",
		"display_name": "Essays",
		"with_draft_publish": true,
		"fields": [
			{"name": "title", "field_type": "text", "required": true},
			{"name": "author", "field_type": "relation", "relation_to": "authors", "relation_type": "belongs_to"},
			{"name": "topics", "field_type": "relation", "relation_to": "topics", "relation_type": "many_to_many"}
		]
	}`},
}

// forEachDialectWithSchemas posts the named schema sets on every dialect the
// run tests and hands the content handler over them to fn.
func forEachDialectWithSchemas(t *testing.T, setIDs []string, fn func(t *testing.T, fx schemaContentFixture)) {
	t.Helper()
	dialects := []struct {
		name string
		pool func(*testing.T) db.DB
	}{
		{"postgres", testdb.Postgres},
		{"mysql", testdb.MySQL},
		{"mssql", testdb.MSSQL},
	}
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			if !testdb.ShouldTest(d.name) {
				t.Skipf("CI_DIALECT != %s", d.name)
			}
			pool := d.pool(t)
			ctx := asSuperAdmin(tenant.WithID(context.Background(), "t1"))

			// The content path needs tables and a registry, and this module
			// builds neither. The supplied engine is the one this repository keeps for exactly this, and
			// it imports nothing but pkg/core, so a test that drives content
			// proves the same extension point an install depends on.
			eng := schemaengine.New(testhost.New(pool))
			for _, id := range setIDs {
				bodies, ok := contentDefaultSchemas[id]
				require.True(t, ok, id)
				var names []string
				for _, body := range bodies {
					var sc domain.Schema
					require.NoError(t, json.Unmarshal([]byte(body), &sc))
					names = append(names, sc.Name)
				}
				t.Cleanup(func() {
					// Children first: a response's foreign key holds the
					// surveys table in place until its own is gone, and a
					// pivot holds both sides of its relation.
					if id == "articles" {
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("articles", "labels"))
					}
					if id == "essays" {
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("essays", "topics"))
					}
					if id == "shelves" {
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("shelves", "pages"))
					}
					if id == "related" {
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("rf_posts", "rf_tags"))
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("rf_posts", "rf_posts"))
					}
					if id == "delivery" {
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+core.PivotTableName("dl_posts", "dl_tags"))
					}
					for i := len(names) - 1; i >= 0; i-- {
						_, _ = pool.Exec(context.Background(), "DROP TABLE "+domain.TableName(names[i]))
					}
				})
				for i, body := range bodies {
					require.NoError(t, eng.Apply(ctx, names[i], json.RawMessage(body)), names[i])
				}
			}
			src := eng.SchemaSource()
			rules := &fixtureRules{eng: eng}
			fn(t, schemaContentFixture{
				ctx:     ctx,
				content: &ContentHandler{store: newTestContentStore(pool, src).WithValueShaper(rules), schemas: src, rules: rules, hooks: hooks.NewRegistry()},
				eng:     eng,
				rules:   rules,
				pool:    pool,
			})
		})
	}
}

// newTestContentStore is the store an install serves content from, read
// caches included, at the default CACHE_TTL, CACHE_MAX_ENTRIES and
// CACHE_LIST_MAX_BYTES. A handler
// test over an uncached store cannot see what a cached row does to a request
// that shares it.
func newTestContentStore(pool db.DB, src core.SchemaSource) *db.ContentStore {
	return newContentStore(pool, src, 60*time.Second, 1000, 64<<20)
}

// create posts one document to the content route and returns the response.
func (fx schemaContentFixture) create(t *testing.T, schema string, data map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"data": data})
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/content/"+schema, strings.NewReader(string(body)))
	r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": schema})
	rr := httptest.NewRecorder()
	fx.content.Create(rr, r)
	return rr
}

// get reads one document back through the content route.
func (fx schemaContentFixture) get(t *testing.T, schema, id string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/content/"+schema+"/"+id, nil)
	r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": schema, "id": id})
	rr := httptest.NewRecorder()
	fx.content.Get(rr, r)
	return rr
}

// createdID decodes the id of a 201 response.
func createdID(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var out struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.NotEmpty(t, out.ID)
	_, err := uuid.Parse(out.ID)
	require.NoError(t, err, "id %q", out.ID)
	return out.ID
}

// createSurvey makes the survey a response has to point at.
func (fx schemaContentFixture) createSurvey(t *testing.T) string {
	t.Helper()
	return createdID(t, fx.create(t, "surveys", map[string]any{
		"name":      "Onboarding",
		"slug":      "onboarding-" + uuid.NewString()[:8],
		"questions": []any{map[string]any{"prompt": "How did you start?", "kind": "text"}},
	}))
}

func dataOf(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out), rr.Body.String())
	return out.Data
}

// Both sets declare status as required with a default. The rules fill the
// default before they validate, and the kernel stores and answers the data
// the rules hand back rather than the body it was sent, on every dialect.
func TestContentHandler_Create_DefaultSatisfiesRequired(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"notes", "surveys"}, func(t *testing.T, fx schemaContentFixture) {
		t.Run("a note without status starts open", func(t *testing.T) {
			rr := fx.create(t, "notes", map[string]any{
				"title": "First", "body": "first",
			})
			id := createdID(t, rr)
			assert.Equal(t, "open", dataOf(t, rr)["status"])

			got := fx.get(t, "notes", id)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			assert.Equal(t, "open", dataOf(t, got)["status"])
		})

		t.Run("a response without status starts new", func(t *testing.T) {
			surveyID := fx.createSurvey(t)
			rr := fx.create(t, "survey_responses", map[string]any{
				"survey": surveyID, "data": map[string]any{"answer": "by reading"},
			})
			id := createdID(t, rr)
			assert.Equal(t, "new", dataOf(t, rr)["status"])

			got := fx.get(t, "survey_responses", id)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			assert.Equal(t, "new", dataOf(t, got)["status"])
		})

		t.Run("a status the caller sends wins over the default", func(t *testing.T) {
			rr := fx.create(t, "notes", map[string]any{
				"title": "Second", "body": "second", "status": "closed",
			})
			createdID(t, rr)
			assert.Equal(t, "closed", dataOf(t, rr)["status"])
		})

		t.Run("a required field with no default is still refused", func(t *testing.T) {
			rr := fx.create(t, "notes", map[string]any{"title": "Untitled"})
			assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), `"body"`)
		})
	})
}

// An update that omits a field leaves it alone. Filling the default in would
// switch a survey back on with every edit of its name.
func TestContentHandler_Update_OmittedFieldIsNotDefaulted(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"surveys"}, func(t *testing.T, fx schemaContentFixture) {
		slug := "onboarding-" + uuid.NewString()[:8]
		questions := []any{map[string]any{"prompt": "How did you start?", "kind": "text"}}
		id := createdID(t, fx.create(t, "surveys", map[string]any{
			"name": "Onboarding", "slug": slug, "questions": questions, "active": false,
		}))

		body, err := json.Marshal(map[string]any{"data": map[string]any{
			"name": "Onboarding survey", "slug": slug, "questions": questions,
		}})
		require.NoError(t, err)
		r := httptest.NewRequest(http.MethodPut, "/api/v1/content/surveys/"+id, strings.NewReader(string(body)))
		r = chiCtx(r.WithContext(fx.ctx), map[string]string{"schema": "surveys", "id": id})
		rr := httptest.NewRecorder()
		fx.content.Update(rr, r)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		got := fx.get(t, "surveys", id)
		require.Equal(t, http.StatusOK, got.Code, got.Body.String())
		data := dataOf(t, got)
		assert.Equal(t, "Onboarding survey", data["name"])
		// A boolean reads back as false or as 0, by dialect. Either is off.
		assert.Contains(t, []any{false, float64(0)}, data["active"], "active was reset to its default")
	})
}
