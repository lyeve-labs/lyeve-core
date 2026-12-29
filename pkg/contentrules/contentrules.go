// Package contentrules applies the rules the Content API applies to a write,
// for a writer outside the engine that stores content rows itself. A writer
// that calls these accepts and refuses exactly what the Content API does, and
// says why in the same words.
//
// The rules come from the schema engine registered on the host, as they do for
// the Content API. A host with no engine, or with one that supplies no rules,
// answers core.ErrNoContentRules, and the writer refuses the write.
//
// ShapeValues answers the values the Content API stores, from the shaper the
// registered engine supplies, for a writer that stores rows itself.
package contentrules

import (
	"context"
	"maps"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// PrepareCreate fills every field data leaves out from its declared default
// and validates the result, in that order, as a create through the Content
// API does: a required field with a default is satisfied by leaving it out. A
// field data carries is kept as sent, an explicit null included, so a null on
// a required field is refused rather than defaulted.
//
// It returns the data to write, and the failures with each message in the
// locale the request on ctx resolved. No failures and no error means the
// write may go ahead. An error means the rules could not be applied, and the
// write must not go ahead.
func PrepareCreate(ctx context.Context, host core.Host, sc *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	data, errs, err := rulesOf(host).PrepareCreate(ctx, sc, data)
	if err != nil {
		return nil, nil, err
	}
	return data, i18n.LocalizeValidation(i18n.LocaleFromCtx(ctx), errs), nil
}

// ValidatePatch validates a partial update the way an update through the
// Content API does. A field patch leaves out is not checked, so a stored value
// the update does not touch never refuses it. A field patch carries gets every
// rule a create applies, so an explicit null on a required field is refused. A
// cross-field rule runs against current with patch laid over it, and only when
// patch names one of its targets. No defaults are filled: a field an update
// leaves out keeps what is stored. An error means the rules could not be
// applied, and the write must not go ahead.
func ValidatePatch(ctx context.Context, host core.Host, sc *core.Schema, patch, current map[string]any) ([]core.SchemaValidationError, error) {
	errs, err := rulesOf(host).ValidatePatch(ctx, sc, patch, current)
	if err != nil {
		return nil, err
	}
	return i18n.LocalizeValidation(i18n.LocaleFromCtx(ctx), errs), nil
}

// CheckCreate answers what PrepareCreate answers, for a caller that only
// checks a body and writes nothing, such as a dry run. The registered
// engine's rules record nothing for it, so a refusal it finds is not counted
// as a refused write. An engine whose rules offer no such check is asked
// through PrepareCreate instead, and an engine that counts refused writes
// then counts this one too.
func CheckCreate(ctx context.Context, host core.Host, sc *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	rules := rulesOf(host)
	check := rules.PrepareCreate
	if c, ok := rules.(core.ContentRulesChecker); ok {
		check = c.CheckCreate
	}
	data, errs, err := check(ctx, sc, data)
	if err != nil {
		return nil, nil, err
	}
	return data, i18n.LocalizeValidation(i18n.LocaleFromCtx(ctx), errs), nil
}

// CheckPatch answers what ValidatePatch answers, for a caller that only
// checks a partial update and writes nothing. The registered engine's rules
// record nothing for it, so a refusal it finds is not counted as a refused
// write. An engine whose rules offer no such check is asked through
// ValidatePatch instead, and an engine that counts refused writes then counts
// this one too.
func CheckPatch(ctx context.Context, host core.Host, sc *core.Schema, patch, current map[string]any) ([]core.SchemaValidationError, error) {
	rules := rulesOf(host)
	check := rules.ValidatePatch
	if c, ok := rules.(core.ContentRulesChecker); ok {
		check = c.CheckPatch
	}
	errs, err := check(ctx, sc, patch, current)
	if err != nil {
		return nil, err
	}
	return i18n.LocalizeValidation(i18n.LocaleFromCtx(ctx), errs), nil
}

// ShapeValues answers the values to store for a create or a partial update,
// as the Content API's store shapes them before it writes: a rich_text field's
// value comes back in the form the registered engine stores it, and an empty
// string comes back as nil in an optional field that is unique or whose type
// has no empty value. A writer that keeps its own SQL calls it after the rules
// pass and stores what it returns.
//
// It returns the data to write, and the failures with each message in the
// locale the request on ctx resolved. No failures and no error means the write
// may go ahead with the data returned. An error means the values could not be
// shaped, and the write must not go ahead. A host whose engine supplies no
// shaper answers core.ErrNoContentValueShaper for data naming a rich_text
// field stored as a document, and only the empty strings change otherwise.
func ShapeValues(ctx context.Context, host core.Host, sc *core.Schema, data map[string]any) (map[string]any, []core.SchemaValidationError, error) {
	data, errs, err := shaperOf(host).ShapeValues(ctx, sc, data)
	if err != nil {
		return nil, nil, err
	}
	return emptyAsNil(sc, data), i18n.LocalizeValidation(i18n.LocaleFromCtx(ctx), errs), nil
}

// emptyAsNil answers data with nil for each empty string the Content API's
// store writes as NULL. It copies data before it changes one, because a
// shaper may answer the caller's own map.
func emptyAsNil(sc *core.Schema, data map[string]any) map[string]any {
	if sc == nil {
		return data
	}
	copied := false
	for _, f := range sc.Fields {
		if data[f.Name] != "" || !domain.EmptyIsNull(f) {
			continue
		}
		if !copied {
			data, copied = maps.Clone(data), true
		}
		data[f.Name] = nil
	}
	return data
}

// shaperOf asks the host for the registered engine's shaper on every call, as
// rulesOf does.
func shaperOf(host core.Host) core.ContentValueShaper {
	if p, ok := host.(core.ContentValueShaperProvider); ok {
		if s := p.ContentValueShaper(); s != nil {
			return s
		}
	}
	return core.AbsentContentValueShaper{}
}

// rulesOf asks the host for the registered engine's rules on every call, so a
// writer built before the engine registered still reads them.
func rulesOf(host core.Host) core.ContentRules {
	if p, ok := host.(core.ContentRulesProvider); ok {
		if r := p.ContentRules(); r != nil {
			return r
		}
	}
	return core.AbsentContentRules{}
}
