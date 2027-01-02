// Package i18n provides localized error codes and messages. Handlers emit
// stable machine-readable codes that resolve to per-locale human-readable
// strings for API responses.
package i18n

import (
	"fmt"
	"sort"
)

// Code is a stable machine-readable identifier for a translatable error.
// Codes follow the pattern COMPONENT_REASON (e.g. AUTH_INVALID_CREDENTIALS).
// The code itself never changes. Only the per-locale message templates change.
type Code string

// Error codes: the canonical registry of every translatable user-facing error.
// Add new codes here and provide translation entries in translations.go.
const (
	// Generic
	CodeInternalError    Code = "INTERNAL_ERROR"
	CodeInvalidBody      Code = "INVALID_BODY"
	CodeNotFound         Code = "NOT_FOUND"
	CodeForbidden        Code = "FORBIDDEN"
	CodeUnauthorized     Code = "UNAUTHORIZED"
	CodeRateLimited      Code = "RATE_LIMITED"
	CodeValidationFailed Code = "VALIDATION_FAILED"

	// Auth
	CodeInvalidCredentials      Code = "AUTH_INVALID_CREDENTIALS"
	CodeSetupAlreadyComplete    Code = "AUTH_SETUP_ALREADY_COMPLETE"
	CodeSetupTokenInvalid       Code = "AUTH_SETUP_TOKEN_INVALID"
	CodeSetupModeRequired       Code = "SETUP_REQUIRED"
	CodePasswordTooShort        Code = "AUTH_PASSWORD_TOO_SHORT"
	CodePasswordTooLong         Code = "AUTH_PASSWORD_TOO_LONG"
	CodePasswordHashFailed      Code = "AUTH_PASSWORD_HASH_FAILED"
	CodePasswordNeedsComplexity Code = "AUTH_PASSWORD_NEEDS_COMPLEXITY"
	CodePasswordTooCommon       Code = "AUTH_PASSWORD_TOO_COMMON"
	CodeUserCreateFailed        Code = "AUTH_USER_CREATE_FAILED"
	CodeTokenSignFailed         Code = "AUTH_TOKEN_SIGN_FAILED"
	CodeChallengeFailed         Code = "AUTH_CHALLENGE_FAILED"
	CodeChallengeExpired        Code = "AUTH_CHALLENGE_EXPIRED"
	CodeMFANotConfigured        Code = "AUTH_MFA_NOT_CONFIGURED"
	CodeMFAInvalidCode          Code = "AUTH_MFA_INVALID_CODE"
	CodeTokenReuse              Code = "AUTH_TOKEN_REUSE"
	CodeTokenRotated            Code = "AUTH_TOKEN_ROTATED"
	CodeTokenExpired            Code = "AUTH_TOKEN_EXPIRED"
	CodeSessionRevoked          Code = "AUTH_SESSION_REVOKED"
	CodeRefreshNotEnabled       Code = "AUTH_REFRESH_NOT_ENABLED"
	CodeMFANotAvailable         Code = "AUTH_MFA_NOT_AVAILABLE"
	CodeAccountLocked           Code = "AUTH_ACCOUNT_LOCKED"
	CodeAccountDisabled         Code = "AUTH_ACCOUNT_DISABLED"
	CodeAccountExpired          Code = "AUTH_ACCOUNT_EXPIRED"
	CodeMFAStoreError           Code = "AUTH_MFA_STORE_ERROR"
	CodeMFALockedOut            Code = "AUTH_MFA_LOCKED_OUT"

	// Users
	CodeUserNotFound  Code = "USER_NOT_FOUND"
	CodeInvalidUserID Code = "USER_INVALID_ID"
	CodeRolesRequired Code = "USER_ROLES_REQUIRED"
	// CodeUserErasurePending refuses to enable or delete an account whose
	// erasure has not finished.
	CodeUserErasurePending Code = "USER_ERASURE_PENDING"
	// CodeUserHeld refuses to delete an account a legal hold covers.
	CodeUserHeld Code = "USER_HELD"
	// CodeUserHoldsUnknown refuses to delete an account while nobody can say
	// whether a legal hold covers it.
	CodeUserHoldsUnknown Code = "USER_HOLDS_UNKNOWN"
	// CodePasskeysNotRemoved refuses to set a password whose reset was to
	// remove the account's passkeys and could not.
	CodePasskeysNotRemoved Code = "PASSKEYS_NOT_REMOVED"
	// CodePasswordNotChangedPasskeysRemoved says a new password could not be
	// stored after the account's passkeys were removed. The same request sent
	// again completes the change.
	CodePasswordNotChangedPasskeysRemoved Code = "PASSWORD_NOT_CHANGED_PASSKEYS_REMOVED"

	// Tenant features
	CodeTenantFeatureWithheld Code = "TENANT_FEATURE_WITHHELD"
	CodeTenantFeatureUnknown  Code = "TENANT_FEATURE_UNKNOWN"
	CodeTenantSlugInvalid     Code = "TENANT_SLUG_INVALID"

	// Schema
	CodeSchemaNotFound  Code = "SCHEMA_NOT_FOUND"
	CodeMigrationFailed Code = "SCHEMA_MIGRATION_FAILED"

	// Content
	CodeContentNotFound Code = "CONTENT_NOT_FOUND"

	// DB
	CodeDatabaseError Code = "DATABASE_ERROR"

	// Availability
	// CodeSessionStoreUnavailable tells a client the session store could not
	// be reached, so its token was neither accepted nor rejected. Distinct
	// from the unauthorized codes on purpose: a client must retry rather than
	// discard the session.
	CodeSessionStoreUnavailable Code = "SESSION_STORE_UNAVAILABLE"
	// CodeSignInBusy tells a client its password was not checked because the
	// engine had no capacity to check it. It comes with Retry-After.
	CodeSignInBusy Code = "AUTH_SIGN_IN_BUSY"
	// CodeDatabaseBusy tells a client no database connection came free in
	// time to serve its request. It comes with Retry-After.
	CodeDatabaseBusy Code = "DATABASE_BUSY"

	// Validation
	CodeValidationRequired       Code = "VALIDATION_REQUIRED"
	CodeValidationMinLength      Code = "VALIDATION_MIN_LENGTH"
	CodeValidationMaxLength      Code = "VALIDATION_MAX_LENGTH"
	CodeValidationMinValue       Code = "VALIDATION_MIN_VALUE"
	CodeValidationMaxValue       Code = "VALIDATION_MAX_VALUE"
	CodeValidationEmail          Code = "VALIDATION_EMAIL"
	CodeValidationUUID           Code = "VALIDATION_UUID"
	CodeValidationURL            Code = "VALIDATION_URL"
	CodeValidationTenantSlug     Code = "VALIDATION_TENANT_SLUG"
	CodeValidationStrongPassword Code = "VALIDATION_STRONG_PASSWORD"
	CodeValidationUnknownField   Code = "VALIDATION_UNKNOWN_FIELD"
	CodeValidationFieldType      Code = "VALIDATION_FIELD_TYPE"
	// CodeValidationRelationTarget refuses a relation whose value names no
	// entry of the caller's tenant. It does not say whether the entry exists
	// elsewhere.
	CodeValidationRelationTarget Code = "VALIDATION_RELATION_TARGET"
	// CodeValidationRelationNotWritable refuses a has_one or has_many value
	// in an entry's data that differs from what a read returns. Its key is on
	// the related entry, so neither the data nor the relations route can
	// change it from this side.
	CodeValidationRelationNotWritable Code = "VALIDATION_RELATION_NOT_WRITABLE"
	// CodeValidationRelationSelfLink refuses a value for a many_to_many from a
	// content type to itself, which has no pivot and so keeps no links.
	CodeValidationRelationSelfLink Code = "VALIDATION_RELATION_SELF_LINK"
	// CodeValidationOwnerNotWritable refuses an owner in an entry's body. The
	// engine records the account that created the entry.
	CodeValidationOwnerNotWritable Code = "VALIDATION_OWNER_NOT_WRITABLE"
	// CodeValidationOrganizationNotWritable refuses an organization in an
	// entry's body. The engine records the one its creator was in.
	CodeValidationOrganizationNotWritable Code = "VALIDATION_ORGANIZATION_NOT_WRITABLE"
	// CodeValidationStatusNotWritable refuses a publication status in the body
	// of a person signed in to a built site. Only staff publish.
	CodeValidationStatusNotWritable Code = "VALIDATION_STATUS_NOT_WRITABLE"
	// CodeValidationStatusNotUpdatable refuses an update whose body asks for
	// another publication status. The publish and unpublish routes change it.
	CodeValidationStatusNotUpdatable Code = "VALIDATION_STATUS_NOT_UPDATABLE"

	// Schema Validation
	CodeSchemaValidationEmail        Code = "SCHEMA_VALIDATION_EMAIL"
	CodeSchemaValidationURL          Code = "SCHEMA_VALIDATION_URL"
	CodeSchemaValidationRegex        Code = "SCHEMA_VALIDATION_REGEX"
	CodeSchemaValidationEnum         Code = "SCHEMA_VALIDATION_ENUM"
	CodeSchemaValidationMin          Code = "SCHEMA_VALIDATION_MIN"
	CodeSchemaValidationMax          Code = "SCHEMA_VALIDATION_MAX"
	CodeSchemaValidationRequiredWith Code = "SCHEMA_VALIDATION_REQUIRED_WITH"
	CodeSchemaValidationRequiredIf   Code = "SCHEMA_VALIDATION_REQUIRED_IF"
	CodeSchemaValidationLtField      Code = "SCHEMA_VALIDATION_LT_FIELD"
	CodeSchemaValidationGtField      Code = "SCHEMA_VALIDATION_GT_FIELD"
	CodeSchemaValidationLteField     Code = "SCHEMA_VALIDATION_LTE_FIELD"
	CodeSchemaValidationGteField     Code = "SCHEMA_VALIDATION_GTE_FIELD"
	CodeSchemaValidationRange        Code = "SCHEMA_VALIDATION_RANGE"
	CodeSchemaValidationCustom       Code = "SCHEMA_VALIDATION_CUSTOM"
	CodeSchemaValidationCrossField   Code = "SCHEMA_VALIDATION_CROSS_FIELD"
	CodeSchemaValidationPrecision    Code = "SCHEMA_VALIDATION_PRECISION"
	CodeSchemaValidationReadOnly     Code = "SCHEMA_VALIDATION_READ_ONLY"
	CodeSchemaValidationSlug         Code = "SCHEMA_VALIDATION_SLUG"
)

// defaultParams returns default template parameters for a code.
// Returns nil for codes that need no parameters.
func defaultParams(c Code) map[string]any {
	switch c {
	case CodePasswordTooShort:
		return map[string]any{"min": 8}
	default:
		return nil
	}
}

// Error returns the translated message for this code in the given locale,
// with template parameters interpolated. Falls back through the locale chain.
func (c Code) Error(loc Locale, params map[string]any) string {
	t := Load(c, loc)
	// Merge default params under caller-supplied params.
	merged := defaultParams(c)
	if merged == nil {
		merged = params
	} else {
		for k, v := range params {
			merged[k] = v
		}
	}
	if merged == nil {
		return t
	}
	return interpolate(t, merged)
}

func interpolate(tmpl string, params map[string]any) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	result := tmpl
	for _, k := range keys {
		placeholder := "{" + k + "}"
		replacement := fmt.Sprint(params[k])
		result = replaceAll(result, placeholder, replacement)
	}
	return result
}

func replaceAll(s, old, new string) string {
	if old == "" {
		return s
	}
	out := make([]byte, 0, len(s))
	for {
		idx := indexOf(s, old)
		if idx < 0 {
			out = append(out, s...)
			break
		}
		out = append(out, s[:idx]...)
		out = append(out, new...)
		s = s[idx+len(old):]
	}
	return string(out)
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
