package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// A content model that points at one schema twice: posts have an author who
// must exist, an editor who need not, and a set of reviewers through a
// pivot, all of them authors. Comments hang off posts and must have one.
// SQL Server refuses a second cascading key, so the engine takes the
// referential actions on itself there, and the three dialects have to agree
// on what deleting an author does.
func applyAuthorsPostsComments(t *testing.T, pool db.DB) (*testRegistry, *db.ContentStore) {
	t.Helper()
	return applyPostsRelatedTo(t, pool, "rda_authors")
}

// applyPostsRelatedTo is applyAuthorsPostsComments with the relations of a
// post spelling the authors' type as authors.
func applyPostsRelatedTo(t *testing.T, pool db.DB, authors string) (*testRegistry, *db.ContentStore) {
	t.Helper()
	ctx := context.Background()
	reg := newTestRegistry(t, pool)
	for _, sc := range []*domain.Schema{
		{Name: "rda_authors", Fields: []domain.SchemaField{{Name: "name", FieldType: "text"}}},
		{Name: "rda_posts", Fields: []domain.SchemaField{
			{Name: "title", FieldType: "text"},
			{Name: "author", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: authors, Required: true},
			{Name: "editor", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: authors},
			{Name: "reviewers", FieldType: "relation", RelationType: domain.RelManyToMany, RelationTo: authors},
		}},
		{Name: "rda_comments", Fields: []domain.SchemaField{
			{Name: "body", FieldType: "text"},
			{Name: "post", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: "rda_posts", Required: true},
		}},
	} {
		if err := reg.Upsert(ctx, sc); err != nil {
			t.Fatalf("apply %s: %v", sc.Name, err)
		}
		if err := reg.Upsert(ctx, sc); err != nil {
			t.Fatalf("upsert %s: %v", sc.Name, err)
		}
	}
	return reg, db.NewContentStore(pool, reg.Source())
}

func TestSchema_TwoRelationsToOneSchemaApplyOnEveryDialect(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		applyAuthorsPostsComments(t, pool)
	})
}

func TestContentStore_DeleteAppliesEveryReferentialAction(t *testing.T) {
	deleteAppliesEveryAction(t, "rda_authors")
}

// A relation's key goes into the table of its target, which a definition can
// spell in another case than the type does.
func TestContentStore_DeleteAppliesTheActionsOfATargetInAnotherCase(t *testing.T) {
	deleteAppliesEveryAction(t, "RDA_Authors")
}

func deleteAppliesEveryAction(t *testing.T, authors string) {
	t.Helper()
	eachDialect(t, func(t *testing.T, pool db.DB) {
		ctx := context.Background()
		reg, store := applyPostsRelatedTo(t, pool, authors)
		insert := func(schema string, data map[string]any) uuid.UUID {
			t.Helper()
			c, err := store.Insert(ctx, schema, data)
			if err != nil {
				t.Fatalf("insert %s: %v", schema, err)
			}
			return c.ID
		}
		gone := func(schema string, id uuid.UUID) bool {
			t.Helper()
			_, err := store.GetByID(ctx, schema, id)
			if err == nil {
				return false
			}
			if !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("get %s: %v", schema, err)
			}
			return true
		}

		ann := insert("rda_authors", map[string]any{"name": "ann"})
		bob := insert("rda_authors", map[string]any{"name": "bob"})
		byAnn := insert("rda_posts", map[string]any{"title": "by ann", "author": ann.String(), "editor": bob.String()})
		byBob := insert("rda_posts", map[string]any{"title": "by bob", "author": bob.String(), "editor": ann.String()})
		onAnns := insert("rda_comments", map[string]any{"body": "c", "post": byAnn.String()})
		onBobs := insert("rda_comments", map[string]any{"body": "c", "post": byBob.String()})

		posts, err := reg.GetByName(ctx, "rda_posts")
		if err != nil {
			t.Fatal(err)
		}
		var reviewers domain.SchemaField
		for _, f := range posts.Fields {
			if f.Name == "reviewers" {
				reviewers = f
			}
		}
		// The pairs are read under the type's own name.
		reviewers.RelationTo = "rda_authors"
		if err := store.SetRelations(ctx, "rda_posts", byBob, reviewers, []uuid.UUID{ann, bob}); err != nil {
			t.Fatalf("set reviewers: %v", err)
		}

		if err := store.Delete(ctx, "rda_authors", ann); err != nil {
			t.Fatalf("delete ann: %v", err)
		}

		// Required: her post goes, and the comment that required the post.
		if !gone("rda_posts", byAnn) {
			t.Error("a post whose required author was deleted is still there")
		}
		if !gone("rda_comments", onAnns) {
			t.Error("a comment on a deleted post is still there")
		}
		// Optional: bob's post stays and loses its editor.
		bobs, err := store.GetByID(ctx, "rda_posts", byBob)
		if err != nil {
			t.Fatalf("bob's post: %v", err)
		}
		if v := bobs.Data["editor_id"]; v != nil && v != "" {
			t.Errorf("editor_id = %v, want NULL", v)
		}
		if gone("rda_comments", onBobs) {
			t.Error("a comment on a surviving post was deleted")
		}
		// Pivot: her pairing goes, his stays.
		left, _, err := store.ListRelated(ctx, "rda_posts", byBob, reviewers, 10, 0, true, core.RowReach{All: true})
		if err != nil {
			t.Fatalf("list reviewers: %v", err)
		}
		if len(left) != 1 || left[0].ID != bob {
			t.Errorf("reviewers after delete = %v, want only bob", left)
		}
		// Deleting nothing is still not found.
		if err := store.Delete(ctx, "rda_authors", ann); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("second delete: %v, want not found", err)
		}
	})
}

// SQL Server finds a type by its name in any case, and an entry can require
// itself. The walk then meets the entry it began with under the name the
// definition has, and deletes it once.
func TestContentStore_DeleteMSSQLOfAnEntryThatRequiresItself(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	pool := testdb.MSSQL(t)
	ctx := context.Background()
	reg := newTestRegistry(t, pool)
	threads := &domain.Schema{Name: "rda_threads", Fields: []domain.SchemaField{
		{Name: "title", FieldType: "text"},
		{Name: "parent", FieldType: "relation", RelationType: domain.RelBelongsTo, RelationTo: "rda_threads", Required: true},
	}}
	require.NoError(t, reg.Upsert(ctx, threads))
	id := uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO _rda_threads (id, tenant_id, title, parent_id) VALUES ($1, '', 'own parent', $1)`, id)
	require.NoError(t, err)

	store := db.NewContentStore(pool, foldingSource{reg.Source()})
	require.NoError(t, store.Delete(ctx, "RDA_Threads", id), "the row went, so the delete says so")
	_, err = store.GetByID(ctx, "rda_threads", id)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// A delete on SQL Server looks up the entries that require the deleted one.
// The first author deleted here has half of all posts, and a plan made for
// that author scans the table for every author after it.
func TestContentStore_DeleteMSSQLSeeksTheEntriesThatRequireIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if !testdb.ShouldTest("mssql") {
		t.Skip("CI_DIALECT != mssql")
	}
	pool := testdb.MSSQL(t)
	ctx := context.Background()
	_, store := applyAuthorsPostsComments(t, pool)
	posts := domain.TableName("rda_posts")
	run := func(stmt string) {
		t.Helper()
		_, err := pool.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	run(`INSERT INTO _rda_authors (id, tenant_id, name) SELECT CAST(HASHBYTES('MD5', CONCAT('a', value)) AS UNIQUEIDENTIFIER), '', 'quiet' FROM GENERATE_SERIES(1, 400)`)
	run(`INSERT INTO ` + posts + ` (id, tenant_id, title, author_id)
		SELECT NEWID(), '', REPLICATE(N'post', 250), CAST(HASHBYTES('MD5', CONCAT('a', value)) AS UNIQUEIDENTIFIER) FROM GENERATE_SERIES(1, 400)`)
	run(`CREATE INDEX ix_rda_posts_author ON ` + posts + ` (author_id)`)

	busy, err := store.Insert(ctx, "rda_authors", map[string]any{"name": "busy"})
	require.NoError(t, err)
	run(`INSERT INTO ` + posts + ` (id, tenant_id, title, author_id)
		SELECT NEWID(), '', REPLICATE(N'post', 250), '` + busy.ID.String() + `' FROM GENERATE_SERIES(1, 400)`)
	run(`UPDATE STATISTICS ` + posts + ` WITH FULLSCAN`)

	// The plan is read from the database's own query store, because a server
	// other tests use drops the plans in its cache within seconds.
	run(`ALTER DATABASE CURRENT SET QUERY_STORE = ON (OPERATION_MODE = READ_WRITE, QUERY_CAPTURE_MODE = ALL)`)
	require.NoError(t, store.Delete(ctx, "rda_authors", busy.ID))
	row, err := pool.QueryRow(ctx, `SELECT TOP 1 p.query_plan
		FROM sys.query_store_plan p
		JOIN sys.query_store_query q ON q.query_id = p.query_id
		JOIN sys.query_store_query_text t ON t.query_text_id = q.query_text_id
		WHERE t.query_sql_text LIKE $1`, "%SELECT id FROM%rda[_]posts%WHERE author[_]id = @p1%")
	require.NoError(t, err)
	var plan string
	require.NoError(t, row.Scan(&plan), "the query store holds the plan of the search")
	assert.Contains(t, plan, `PhysicalOp="Index Seek"`)
	assert.NotContains(t, plan, `Scan"`, "the kept plan reads every post")
}

// The behavior test above reads a delete three tables away from the key that
// carries it. This one reads the key.
//
// MySQL parses a column-level REFERENCES clause and discards it without a
// word, so the keys have to be read back from the catalog to prove they exist.
func TestSchema_RelationsCreateRealForeignKeys(t *testing.T) {
	eachDialect(t, func(t *testing.T, pool db.DB) {
		applyAuthorsPostsComments(t, pool)

		var q string
		switch pool.Engine() {
		case "mssql":
			q = `SELECT OBJECT_NAME(fk.parent_object_id), fk.delete_referential_action_desc
			     FROM sys.foreign_keys fk
			     WHERE OBJECT_NAME(fk.parent_object_id) IN ('_rda_posts', '_rda_comments')`
		case "mysql":
			q = `SELECT TABLE_NAME, DELETE_RULE FROM information_schema.REFERENTIAL_CONSTRAINTS
			     WHERE CONSTRAINT_SCHEMA = DATABASE() AND TABLE_NAME IN ('_rda_posts', '_rda_comments')`
		default:
			// confdeltype is a single character, not a word.
			q = `SELECT c.conrelid::regclass::text,
			            CASE c.confdeltype WHEN 'c' THEN 'CASCADE' WHEN 'n' THEN 'SET NULL'
			                               WHEN 'a' THEN 'NO ACTION' WHEN 'r' THEN 'RESTRICT'
			                               ELSE c.confdeltype::text END
			     FROM pg_constraint c
			     WHERE c.contype = 'f' AND c.conrelid::regclass::text IN ('_rda_posts', '_rda_comments')`
		}
		rows, err := pool.Query(context.Background(), q)
		if err != nil {
			t.Fatalf("read constraints: %v", err)
		}
		defer rows.Close()
		// Two keys on posts (author, editor) and one on comments. Each
		// carries the action the field declares, except on SQL Server, where
		// every key is NO ACTION and the content store applies the action.
		rules := map[string]int{}
		keys := 0
		for rows.Next() {
			var table, rule string
			if err := rows.Scan(&table, &rule); err != nil {
				t.Fatalf("scan: %v", err)
			}
			keys++
			rules[strings.ToUpper(strings.ReplaceAll(rule, "_", " "))]++
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		if keys != 3 {
			t.Fatalf("belongs_to foreign keys = %d, want 3: a relation declared as a column clause leaves no key behind", keys)
		}
		want := map[string]int{"CASCADE": 2, "SET NULL": 1}
		if pool.Engine() == "mssql" {
			want = map[string]int{"NO ACTION": 3}
		}
		for action, n := range want {
			if rules[action] != n {
				t.Errorf("keys with ON DELETE %s = %d, want %d (all: %v)", action, rules[action], n, rules)
			}
		}
	})
}
