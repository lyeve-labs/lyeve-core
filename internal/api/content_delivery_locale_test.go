package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// deliveryLocalizer stands in for a localizer that serves delivery. It
// serves fr alone, compared byte for byte, and answers each row with title
// and body translated and the keys of overlay laid over them, the way a
// translation body can carry more than the schema marks. inPlace writes
// those keys into the rows it was given and answers them, as a localizer
// that breaks the contract does, and nested writes into the related records
// populate put in each row. It records every page it is asked for and
// the Accept-Language preference its context carries. fail, short and
// resolved make it answer the failures a plugin can answer.
type deliveryLocalizer struct {
	recordingLocalizer
	pages         []deliveryPage
	headerLocales []string
	overlay       map[string]any
	inPlace       bool
	nested        bool
	fail          error
	short         bool
	resolved      *string
}

// deliveryPage is one call to LocalizeDelivery.
type deliveryPage struct {
	schema string
	ids    []string
	locale string
}

func (f *deliveryLocalizer) LocalizeDelivery(ctx context.Context, schema string, entryIDs []string, locale string, data []map[string]any) ([]map[string]any, []string, bool, error) {
	f.pages = append(f.pages, deliveryPage{schema: schema, ids: slices.Clone(entryIDs), locale: locale})
	f.headerLocales = append(f.headerLocales, core.ContentLocaleFromCtx(ctx))
	if f.fail != nil {
		return nil, nil, false, f.fail
	}
	if locale != "fr" {
		return nil, nil, false, nil
	}
	out := make([]map[string]any, len(data))
	resolved := make([]string, len(data))
	for i, row := range data {
		if author, ok := row["author"].(map[string]any); ok && f.nested {
			author["name"] = "planted"
			if badge, ok := author["badge"].(map[string]any); ok {
				badge["label"] = "planted"
			}
		}
		m := row
		if !f.inPlace {
			m = maps.Clone(row)
		}
		m["title"] = "Titre"
		m["body"] = "premier"
		maps.Copy(m, f.overlay)
		out[i] = m
		resolved[i] = "fr"
		if f.resolved != nil {
			resolved[i] = *f.resolved
		}
	}
	if f.short {
		out = out[:len(out)-1]
	}
	return out, resolved, true, nil
}

// deliveredItem is one entry of a delivery answer with the locale it was
// served in.
type deliveredItem struct {
	ID             string         `json:"id"`
	Data           map[string]any `json:"data"`
	ResolvedLocale string         `json:"resolved_locale"`
}

// deliveredItems decodes a 200 delivery answer, a list or one entry, into
// its entries.
func deliveredItems(t *testing.T, rr *httptest.ResponseRecorder) []deliveredItem {
	t.Helper()
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var items []deliveredItem
	if strings.HasPrefix(rr.Body.String(), "[") {
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &items), rr.Body.String())
		return items
	}
	var one deliveredItem
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &one), rr.Body.String())
	return append(items, one)
}

// withQuery adds q to target, after its own query when it has one.
func withQuery(target, q string) string {
	if strings.Contains(target, "?") {
		return target + "&" + q
	}
	return target + "?" + q
}

// variesOnLanguage reports whether a response names Accept-Language in Vary.
func variesOnLanguage(rr *httptest.ResponseRecorder) bool {
	return strings.Contains(strings.ToLower(strings.Join(rr.Header().Values("Vary"), ",")), "accept-language")
}

// A locale the tenant serves answers each published entry with its
// localized fields and the locale they came from, asking the localizer once
// per page.
func TestDelivery_LocaleServesTheLocalizedFields(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		loc := &deliveryLocalizer{}
		rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
		one := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})
		two := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub two", "body": "second"})
		rg.post(t, "t1", "dl_posts", "draft", map[string]any{"title": "draft", "body": "third"})

		items := deliveredItems(t, rg.get(t, deliveryHostA, deliveryPostsPath+"?locale=fr", nil))
		require.Len(t, items, 2)
		for _, it := range items {
			assert.Equal(t, "premier", it.Data["body"])
			assert.Equal(t, "fr", it.ResolvedLocale)
		}
		require.Len(t, loc.pages, 1)
		assert.Equal(t, "dl_posts", loc.pages[0].schema)
		assert.Equal(t, "fr", loc.pages[0].locale)
		assert.ElementsMatch(t, []string{one, two}, loc.pages[0].ids)

		items = deliveredItems(t, rg.get(t, deliveryHostA, deliveryPostsPath+"/"+one+"?locale=fr", nil))
		require.Len(t, items, 1)
		assert.Equal(t, "premier", items[0].Data["body"])
		assert.Equal(t, "fr", items[0].ResolvedLocale)
		require.Len(t, loc.pages, 2)
		assert.Equal(t, []string{one}, loc.pages[1].ids)
	})
}

// A localized answer keeps the delivery cache policy, varies on no request
// header, and carries an ETag of its own, so a cache keys it by its URL and
// revalidates it per locale.
func TestDelivery_LocalizedAnswerIsCachedPerLocale(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: &deliveryLocalizer{}}))
		id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})

		for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
			plain := rg.get(t, deliveryHostA, path, nil)
			french := rg.get(t, deliveryHostA, path+"?locale=fr", nil)
			require.Equal(t, http.StatusOK, plain.Code, plain.Body.String())
			require.Equal(t, http.StatusOK, french.Code, french.Body.String())
			assert.Equal(t, deliveryPublicCC, french.Header().Get("Cache-Control"), path)
			assert.False(t, variesOnLanguage(french), path)
			tag := french.Header().Get("ETag")
			assert.Regexp(t, `^"[0-9a-f]{64}"$`, tag, path)
			assert.NotEqual(t, plain.Header().Get("ETag"), tag, path)

			again := rg.get(t, deliveryHostA, path+"?locale=fr", func(r *http.Request) { r.Header.Set("If-None-Match", tag) })
			assert.Equal(t, http.StatusNotModified, again.Code, path)
			other := rg.get(t, deliveryHostA, path+"?locale=fr", func(r *http.Request) {
				r.Header.Set("If-None-Match", plain.Header().Get("ETag"))
			})
			assert.Equal(t, http.StatusOK, other.Code, path)
		}
	})
}

// A locale the tenant does not serve answers 404, never the source fields,
// and answers alike on an empty page, so no offset tells it apart. The
// value reaches the localizer as written.
func TestDelivery_UnservedLocaleAnswersNotFound(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		loc := &deliveryLocalizer{}
		rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
		id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})

		for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
			for _, q := range []string{"?locale=de", "?locale=FR", "?locale=fr_FR"} {
				rr := rg.get(t, deliveryHostA, path+q, nil)
				assert.Equal(t, http.StatusNotFound, rr.Code, path+q)
				assert.Contains(t, rr.Header().Get("Cache-Control"), "no-store", path+q)
				assert.NotContains(t, rr.Body.String(), "first", path+q)
			}
		}
		require.NotEmpty(t, loc.pages)
		assert.Equal(t, "FR", loc.pages[1].locale)

		rr := rg.get(t, deliveryHostA, deliveryPostsPath+"?locale=de&offset=50", nil)
		assert.Equal(t, http.StatusNotFound, rr.Code)
		rr = rg.get(t, deliveryHostA, deliveryPostsPath+"?locale=fr&offset=50", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `[]`, rr.Body.String())
		last := loc.pages[len(loc.pages)-1]
		assert.Equal(t, "fr", last.locale)
		assert.Empty(t, last.ids)
	})
}

// With no localizer, or one that predates delivery, a locale answers 404
// and the localizer is never asked.
func TestDelivery_LocaleWithoutDeliveryLocalizerAnswersNotFound(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		older := &recordingLocalizer{}
		rigs := map[string]*deliveryRig{
			"no provider":        newDeliveryRig(t, fx, nil),
			"nothing registered": newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{})),
			"predates delivery":  newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: older})),
		}
		id := rigs["no provider"].post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})

		for name, rg := range rigs {
			for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
				assert.Equal(t, http.StatusOK, rg.get(t, deliveryHostA, path, nil).Code, name+" "+path)
				rr := rg.get(t, deliveryHostA, path+"?locale=fr", nil)
				assert.Equal(t, http.StatusNotFound, rr.Code, name+" "+path)
				assert.Contains(t, rr.Header().Get("Cache-Control"), "no-store", name+" "+path)
			}
		}
		assert.Empty(t, older.locales)
	})
}

// A locale that is empty, padded, repeated or not a language tag is refused
// as written, never trimmed, and the localizer is not asked.
func TestDelivery_MalformedLocaleIsRefused(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		loc := &deliveryLocalizer{}
		rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
		id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})

		for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
			for _, q := range []string{
				"?locale=", "?locale=%20fr", "?locale=fr%20", "?locale=+fr", "?locale=not%20a%20tag",
				"?locale=fr&locale=fr", "?locale=fr-" + strings.Repeat("x", 40),
			} {
				rr := rg.get(t, deliveryHostA, path+q, nil)
				assert.Equal(t, http.StatusBadRequest, rr.Code, path+q)
				assert.Contains(t, rr.Header().Get("Cache-Control"), "no-store", path+q)
			}
		}
		assert.Empty(t, loc.pages)
	})
}

// A localizer that fails, answers a page that does not line up with the
// one it was given, or names a locale that is not a language tag, answers
// 503 with a static message, never the source fields and never the
// localizer's own words.
func TestDelivery_LocalizerFailureAnswersUnavailable(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		empty, notATag := "", "not a tag"
		cases := map[string]*deliveryLocalizer{
			"error":            {fail: errors.New(`pq: relation "translations_store" does not exist`)},
			"misaligned":       {short: true},
			"empty locale":     {resolved: &empty},
			"locale not a tag": {resolved: &notATag},
		}
		var id string
		for name, loc := range cases {
			rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
			if id == "" {
				id = rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})
			}
			for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
				rr := rg.get(t, deliveryHostA, path+"?locale=fr", nil)
				assert.Equal(t, http.StatusServiceUnavailable, rr.Code, name+" "+path)
				assert.Contains(t, rr.Body.String(), "localization unavailable", name+" "+path)
				assert.Contains(t, rr.Header().Get("Cache-Control"), "no-store", name+" "+path)
				for _, leak := range []string{"translations_store", "first", "premier", "not a tag"} {
					assert.NotContains(t, rr.Body.String(), leak, name+" "+path)
				}
			}
		}
	})
}

// A localizer replaces only the fields the schema marks localized. Every
// other key it answers, a system column, a foreign key, a private field, a
// field the schema does not mark and a key the schema does not have, is
// served as the source row holds it, or not at all. That holds for a
// localizer that writes into the rows it was given too.
func TestDelivery_LocalizedFieldGuard(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		for name, inPlace := range map[string]bool{"answers copies": false, "writes in place": true} {
			t.Run(name, func(t *testing.T) { checkLocalizedFieldGuard(t, fx, inPlace) })
		}
	})
}

func checkLocalizedFieldGuard(t *testing.T, fx schemaContentFixture, inPlace bool) {
	t.Helper()
	loc := &deliveryLocalizer{inPlace: inPlace, overlay: map[string]any{
		"_status":         "draft",
		"_locale":         "de",
		"author_id":       uuid.NewString(),
		"id":              uuid.NewString(),
		"meta":            map[string]any{"seo": "planted"},
		"secret":          "leak",
		"tally":           7,
		"rank":            99,
		"resolved_locale": "de",
	}}
	rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
	id := rg.post(t, "t1", "dl_posts", "published", map[string]any{
		"title": "pub", "body": "first", "secret": "hidden", "tally": 3, "rank": 3,
	})

	for _, path := range []string{deliveryPostsPath + "?filters[id]=" + id, deliveryPostsPath + "/" + id} {
		plain := deliveredItems(t, rg.get(t, deliveryHostA, path, nil))
		french := deliveredItems(t, rg.get(t, deliveryHostA, withQuery(path, "locale=fr"), nil))
		require.Len(t, plain, 1, path)
		require.Len(t, french, 1, path)
		assert.Equal(t, "premier", french[0].Data["body"], path)
		assert.Equal(t, "fr", french[0].ResolvedLocale, path)
		for k := range french[0].Data {
			if _, ok := plain[0].Data[k]; !ok {
				t.Errorf("%s: key %q served only in the localized answer", path, k)
			}
		}
		for k := range plain[0].Data {
			if k == "body" {
				continue
			}
			assert.Equal(t, plain[0].Data[k], french[0].Data[k], path+" "+k)
		}
	}
}

// A localizer cannot replace a populated relation or write inside it: the
// related record, and the one populated inside it, are served as the source
// read them, whatever the localizer answers or writes.
func TestDelivery_LocalizedPopulateKeepsTheRelatedRecord(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		modes := map[string]deliveryLocalizer{
			"answers copies":                   {},
			"writes in place":                  {inPlace: true},
			"writes inside the related record": {nested: true},
		}
		for name, mode := range modes {
			t.Run(name, func(t *testing.T) {
				loc := &deliveryLocalizer{inPlace: mode.inPlace, nested: mode.nested, overlay: map[string]any{
					"author": map[string]any{"id": uuid.NewString(), "name": "planted"},
				}}
				if mode.nested {
					loc.overlay = nil
				}
				rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
				tag := rg.post(t, "t1", "dl_tags", "", map[string]any{"label": "go"})
				author := rg.post(t, "t1", "dl_people", "published", map[string]any{"name": "Ada", "badge": tag})
				id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first", "author": author})

				for _, path := range []string{deliveryPostsPath + "?filters[id]=" + id, deliveryPostsPath + "/" + id} {
					plain := deliveredItems(t, rg.get(t, deliveryHostA, withQuery(path, "populate=author.badge"), nil))
					french := deliveredItems(t, rg.get(t, deliveryHostA, withQuery(path, "populate=author.badge&locale=fr"), nil))
					require.Len(t, plain, 1, path)
					require.Len(t, french, 1, path)
					require.IsType(t, map[string]any{}, plain[0].Data["author"], path)
					require.IsType(t, map[string]any{}, plain[0].Data["author"].(map[string]any)["badge"], path)
					assert.Equal(t, plain[0].Data["author"], french[0].Data["author"], path)
					assert.Equal(t, "premier", french[0].Data["body"], path)
				}
			})
		}
	})
}

// A locale on an entry that is not published answers what a missing entry
// answers, with or without the locale, and the localizer is not asked.
func TestDelivery_LocaleOnUnpublishedEntryAnswersNotFound(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		loc := &deliveryLocalizer{}
		rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
		draft := rg.post(t, "t1", "dl_posts", "draft", map[string]any{"title": "draft", "body": "first"})

		missing := rg.get(t, deliveryHostA, deliveryPostsPath+"/"+uuid.NewString(), nil)
		require.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
		for _, q := range []string{"?locale=de", "?locale=fr", ""} {
			for _, target := range []string{draft, uuid.NewString()} {
				rr := rg.get(t, deliveryHostA, deliveryPostsPath+"/"+target+q, nil)
				assert.Equal(t, http.StatusNotFound, rr.Code, q)
				assert.Contains(t, rr.Header().Get("Cache-Control"), "no-store", q)
				assert.JSONEq(t, stripRequestID(t, missing.Body.String()), stripRequestID(t, rr.Body.String()), q)
			}
		}
		assert.Empty(t, loc.pages)
	})
}

// Accept-Language never reaches delivery: without locale the answer is
// the source answer byte for byte and the localizer is not asked, and with
// locale the header does not change which locale is asked for.
func TestDelivery_AcceptLanguageDoesNotChangeTheAnswer(t *testing.T) {
	forEachDialectWithSchemas(t, []string{"delivery"}, func(t *testing.T, fx schemaContentFixture) {
		loc := &deliveryLocalizer{}
		rg := newDeliveryRig(t, fx, nil, WithContentLocalizer(&localizerProvider{l: loc}))
		id := rg.post(t, "t1", "dl_posts", "published", map[string]any{"title": "pub", "body": "first"})
		lang := func(tag string) func(*http.Request) {
			return func(r *http.Request) { r.Header.Set("Accept-Language", tag) }
		}

		for _, path := range []string{deliveryPostsPath, deliveryPostsPath + "/" + id} {
			plain := rg.get(t, deliveryHostA, path, nil)
			french := rg.get(t, deliveryHostA, path, lang("fr"))
			require.Equal(t, http.StatusOK, french.Code, french.Body.String())
			assert.Equal(t, plain.Body.String(), french.Body.String(), path)
			assert.Equal(t, plain.Header().Get("ETag"), french.Header().Get("ETag"), path)
			assert.NotContains(t, french.Body.String(), "resolved_locale", path)
			assert.False(t, variesOnLanguage(french), path)
			assert.Empty(t, loc.pages, path)

			asked := rg.get(t, deliveryHostA, path+"?locale=fr", lang("de"))
			require.Equal(t, http.StatusOK, asked.Code, asked.Body.String())
			assert.False(t, variesOnLanguage(asked), path)
			require.Len(t, loc.pages, 1, path)
			assert.Equal(t, "fr", loc.pages[0].locale, path)
			assert.Equal(t, []string{""}, loc.headerLocales, path)
			assert.Equal(t, http.StatusNotFound, rg.get(t, deliveryHostA, path+"?locale=de", lang("fr")).Code, path)
			loc.pages, loc.headerLocales = nil, nil
		}
	})
}

// A write anywhere inside the copy, a nested record, a slice of records or a
// record inside a slice, leaves the row it was copied from as it was.
func TestDeepCopyRow_WritesDoNotReachTheRow(t *testing.T) {
	row := map[string]any{
		"title":   "pub",
		"author":  map[string]any{"name": "Ada", "badge": map[string]any{"label": "go"}},
		"tags":    []map[string]any{{"label": "go"}},
		"mixed":   []any{map[string]any{"label": "go"}, "plain"},
		"missing": nil,
	}
	want := map[string]any{
		"title":   "pub",
		"author":  map[string]any{"name": "Ada", "badge": map[string]any{"label": "go"}},
		"tags":    []map[string]any{{"label": "go"}},
		"mixed":   []any{map[string]any{"label": "go"}, "plain"},
		"missing": nil,
	}
	cp := deepCopyRow(row)
	require.Equal(t, want, cp)

	cp["title"] = "planted"
	cp["author"].(map[string]any)["name"] = "planted"
	cp["author"].(map[string]any)["badge"].(map[string]any)["label"] = "planted"
	cp["tags"].([]map[string]any)[0]["label"] = "planted"
	cp["mixed"].([]any)[0].(map[string]any)["label"] = "planted"
	cp["mixed"].([]any)[1] = "planted"
	assert.Equal(t, want, row)
	assert.Nil(t, deepCopyRow(nil))
}
