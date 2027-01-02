package i18n

// translations is the canonical message catalog.
// Outer key: error code. Inner key: locale primary subtag.
// Fallback chain is applied by Load().
var translations = map[Code]map[string]string{
	// Generic
	CodeInternalError: {
		"en": "An internal error occurred. Please try again later.",
		"fr": "Une erreur interne s'est produite. Veuillez réessayer plus tard.",
	},
	CodeInvalidBody: {
		"en": "The request body is invalid or could not be parsed.",
		"fr": "Le corps de la requête est invalide ou n'a pas pu être analysé.",
	},
	CodeNotFound: {
		"en": "The requested resource was not found.",
		"fr": "La ressource demandée est introuvable.",
	},
	CodeForbidden: {
		"en": "You do not have permission to perform this action.",
		"fr": "Vous n'avez pas l'autorisation d'effectuer cette action.",
	},
	CodeUnauthorized: {
		"en": "Authentication is required to access this resource.",
		"fr": "Une authentification est requise pour accéder à cette ressource.",
	},
	CodeRateLimited: {
		"en": "Too many requests. Please slow down and try again later.",
		"fr": "Trop de requêtes. Veuillez ralentir et réessayer plus tard.",
	},
	CodeValidationFailed: {
		"en": "The provided data failed validation.",
		"fr": "Les données fournies n'ont pas passé la validation.",
	},

	// Auth
	CodeInvalidCredentials: {
		"en": "Invalid email or password.",
		"fr": "Email ou mot de passe invalide.",
	},
	CodeSetupAlreadyComplete: {
		"en": "The initial setup has already been completed.",
		"fr": "La configuration initiale a déjà été effectuée.",
	},
	CodeSetupModeRequired: {
		"en": "The engine is in setup mode and serves nothing until its configuration is complete. Open the admin to see what to set.",
		"fr": "Le moteur est en mode configuration et ne sert rien tant que sa configuration n'est pas complète. Ouvrez l'administration pour voir quoi définir.",
	},
	CodeSetupTokenInvalid: {
		"en": "A valid setup token is required. Use LYEVE_SETUP_TOKEN, or the token the engine printed to its standard error at startup.",
		"fr": "Un jeton de configuration valide est requis. Utilisez LYEVE_SETUP_TOKEN, ou le jeton que le moteur a écrit sur sa sortie d'erreur standard au démarrage.",
	},
	CodePasswordTooShort: {
		"en": "Password must be at least {min} characters.",
		"fr": "Le mot de passe doit comporter au moins {min} caractères.",
	},
	CodePasswordTooLong: {
		"en": "Password must be at most {max} bytes. A character outside ASCII takes two bytes or more.",
		"fr": "Le mot de passe ne doit pas dépasser {max} octets. Un caractère hors ASCII occupe deux octets ou plus.",
	},
	CodePasswordHashFailed: {
		"en": "Failed to process the password. Please try again.",
		"fr": "Échec du traitement du mot de passe. Veuillez réessayer.",
	},
	CodePasswordNeedsComplexity: {
		"en": "Password must contain at least one uppercase letter, one lowercase letter, and one digit.",
		"fr": "Le mot de passe doit contenir au moins une lettre majuscule, une lettre minuscule et un chiffre.",
	},
	CodePasswordTooCommon: {
		"en": "This password is too common. Please choose a more unique password.",
		"fr": "Ce mot de passe est trop courant. Veuillez choisir un mot de passe plus unique.",
	},
	CodeUserCreateFailed: {
		"en": "Failed to create the user account.",
		"fr": "Échec de la création du compte utilisateur.",
	},
	CodeTokenSignFailed: {
		"en": "Failed to issue an authentication token.",
		"fr": "Échec de l'émission du jeton d'authentification.",
	},
	CodeChallengeFailed: {
		"en": "Failed to issue the MFA challenge.",
		"fr": "Échec de l'émission du défi MFA.",
	},
	CodeChallengeExpired: {
		"en": "The MFA challenge has expired. Please log in again.",
		"fr": "Le défi MFA a expiré. Veuillez vous reconnecter.",
	},
	CodeMFANotConfigured: {
		"en": "This account has no authenticator app. If it has a passkey, finish signing in with the passkey.",
		"fr": "Ce compte n'a pas d'application d'authentification. S'il possède une clé d'accès, terminez la connexion avec celle-ci.",
	},
	CodeMFAInvalidCode: {
		"en": "The provided verification code is invalid.",
		"fr": "Le code de vérification fourni est invalide.",
	},
	CodeTokenReuse: {
		"en": "Refresh token reuse detected. This session has been revoked for security.",
		"fr": "Réutilisation du jeton détectée. Cette session a été révoquée par sécurité.",
	},
	CodeTokenRotated: {
		"en": "This refresh token was renewed by another request a moment ago. Continue with the newest one.",
		"fr": "Ce jeton a été renouvelé par une autre requête il y a un instant. Continuez avec le plus récent.",
	},
	CodeTokenExpired: {
		"en": "Your session has expired. Please log in again.",
		"fr": "Votre session a expiré. Veuillez vous reconnecter.",
	},
	CodeSessionRevoked: {
		"en": "This session has been revoked.",
		"fr": "Cette session a été révoquée.",
	},
	CodeRefreshNotEnabled: {
		"en": "Refresh tokens are not enabled on this engine.",
		"fr": "Les jetons de rafraîchissement ne sont pas activés sur ce moteur.",
	},
	CodeMFANotAvailable: {
		"en": "Multi-factor authentication is not available on this engine.",
		"fr": "L'authentification multi-facteurs n'est pas disponible sur ce moteur.",
	},
	CodeAccountLocked: {
		"en": "This account has been temporarily locked due to too many failed login attempts. Please try again later.",
		"fr": "Ce compte a été temporairement verrouillé en raison d'un trop grand nombre de tentatives de connexion échouées. Veuillez réessayer plus tard.",
	},
	CodeAccountDisabled: {
		"en": "This account has been disabled. Please contact your administrator.",
		"fr": "Ce compte a été désactivé. Veuillez contacter votre administrateur.",
	},
	CodeAccountExpired: {
		"en": "This account has expired. Please contact your administrator.",
		"fr": "Ce compte a expiré. Veuillez contacter votre administrateur.",
	},
	CodeMFAStoreError: {
		"en": "Multi-factor authentication is temporarily unavailable. Please try again later.",
		"fr": "L'authentification multi-facteurs est temporairement indisponible. Veuillez réessayer plus tard.",
	},
	CodeMFALockedOut: {
		"en": "Too many MFA verification attempts. Please log in again to receive a new challenge.",
		"fr": "Trop de tentatives de vérification MFA. Veuillez vous reconnecter pour obtenir un nouveau défi.",
	},

	// Users
	CodeUserNotFound: {
		"en": "The requested user was not found.",
		"fr": "L'utilisateur demandé est introuvable.",
	},
	CodeInvalidUserID: {
		"en": "The user ID is not valid.",
		"fr": "L'identifiant utilisateur n'est pas valide.",
	},
	CodeRolesRequired: {
		"en": "At least one role is required.",
		"fr": "Au moins un rôle est requis.",
	},
	CodeUserErasurePending: {
		"en": "The account cannot be enabled or deleted until its erasure is complete.",
		"fr": "Le compte ne peut être ni réactivé ni supprimé avant la fin de son effacement.",
	},
	CodeUserHeld: {
		"en": "The account is under a legal hold and cannot be deleted until the hold is released.",
		"fr": "Le compte fait l'objet d'une conservation légale et ne peut pas être supprimé avant la levée de celle-ci.",
	},
	CodeUserHoldsUnknown: {
		"en": "The legal hold status could not be read, so the account was not deleted. Try again.",
		"fr": "L'état de conservation légale n'a pas pu être lu, le compte n'a donc pas été supprimé. Réessayez.",
	},
	CodePasskeysNotRemoved: {
		"en": "The passkeys could not be removed, so the password was not changed. Try again.",
		"fr": "Les clés d'accès n'ont pas pu être supprimées, le mot de passe n'a donc pas été modifié. Réessayez.",
	},
	CodePasswordNotChangedPasskeysRemoved: {
		"en": "The passkeys were removed, but the new password could not be saved. Try again.",
		"fr": "Les clés d'accès ont été supprimées, mais le nouveau mot de passe n'a pas pu être enregistré. Réessayez.",
	},

	// Tenant features
	CodeTenantFeatureWithheld: {
		"en": "This feature is not available to this tenant.",
		"fr": "Cette fonctionnalité n'est pas disponible pour ce locataire.",
	},
	CodeTenantFeatureUnknown: {
		"en": "{name} is not a plugin this engine serves.",
		"fr": "{name} n'est pas un plugin servi par ce moteur.",
	},
	CodeTenantSlugInvalid: {
		"en": "The tenant must be a slug: a lower-case letter, then letters, digits or underscores.",
		"fr": "Le locataire doit être un identifiant : une lettre minuscule, puis des lettres, des chiffres ou des tirets bas.",
	},

	// Schema
	CodeSchemaNotFound: {
		"en": "The requested content type was not found.",
		"fr": "Le type de contenu demandé est introuvable.",
	},
	CodeMigrationFailed: {
		"en": "The database migration failed. Check the engine's logs for details.",
		"fr": "La migration de base de données a échoué. Consultez les journaux du moteur pour plus de détails.",
	},

	// Content
	CodeContentNotFound: {
		"en": "The requested content was not found.",
		"fr": "Le contenu demandé est introuvable.",
	},

	// DB
	CodeDatabaseError: {
		"en": "A database error occurred. Please try again later.",
		"fr": "Une erreur de base de données s'est produite. Veuillez réessayer plus tard.",
	},

	// Availability
	CodeSessionStoreUnavailable: {
		"en": "The session store is temporarily unavailable. Please try again.",
		"fr": "Le magasin de sessions est temporairement indisponible. Veuillez réessayer.",
	},
	CodeSignInBusy: {
		"en": "Sign-in is busy. Please try again in a moment.",
		"fr": "La connexion est momentanément saturée. Veuillez réessayer dans un instant.",
	},
	CodeDatabaseBusy: {
		"en": "The server is busy. Please try again in a moment.",
		"fr": "Le serveur est momentanément saturé. Veuillez réessayer dans un instant.",
	},

	// Validation
	CodeValidationRequired: {
		"en": "The field {field} is required.",
		"fr": "Le champ {field} est obligatoire.",
	},
	CodeValidationMinLength: {
		"en": "The field {field} must be at least {min} characters.",
		"fr": "Le champ {field} doit comporter au moins {min} caractères.",
	},
	CodeValidationMaxLength: {
		"en": "The field {field} must not exceed {max} characters.",
		"fr": "Le champ {field} ne doit pas dépasser {max} caractères.",
	},
	CodeValidationMinValue: {
		"en": "The field {field} must be at least {min}.",
		"fr": "Le champ {field} doit être au moins {min}.",
	},
	CodeValidationMaxValue: {
		"en": "The field {field} must not exceed {max}.",
		"fr": "Le champ {field} ne doit pas dépasser {max}.",
	},
	CodeValidationFieldType: {
		"en": "The field {field} must be of type {expected}.",
		"fr": "Le champ {field} doit être de type {expected}.",
	},
	CodeValidationEmail: {
		"en": "The field {field} must be a valid email address.",
		"fr": "Le champ {field} doit être une adresse email valide.",
	},
	CodeValidationUUID: {
		"en": "The field {field} must be a valid UUID.",
		"fr": "Le champ {field} doit être un UUID valide.",
	},
	CodeValidationURL: {
		"en": "The field {field} must be a valid URL.",
		"fr": "Le champ {field} doit être une URL valide.",
	},
	CodeValidationTenantSlug: {
		"en": "The field {field} must be a valid tenant slug (lowercase letters, digits, and hyphens; 3-63 characters).",
		"fr": "Le champ {field} doit être un identifiant de locataire valide (lettres minuscules, chiffres et tirets; 3-63 caractères).",
	},
	CodeValidationStrongPassword: {
		"en": "The field {field} must contain at least one uppercase letter, one lowercase letter, one digit, and one special character.",
		"fr": "Le champ {field} doit contenir au moins une lettre majuscule, une lettre minuscule, un chiffre et un caractère spécial.",
	},
	CodeValidationUnknownField: {
		"en": "The field {field} failed validation.",
		"fr": "Le champ {field} n'a pas passé la validation.",
	},
	CodeValidationRelationTarget: {
		"en": "The field {field} must name an existing entry.",
		"fr": "Le champ {field} doit désigner une entrée existante.",
	},
	CodeValidationRelationNotWritable: {
		"en": "The field {field} is not written in an entry body or through the relations route. Set the belongs_to field on the related entry instead.",
		"fr": "Le champ {field} ne s'écrit ni dans le corps d'une entrée ni par la route des relations. Renseignez plutôt le champ belongs_to de l'entrée liée.",
	},
	CodeValidationRelationSelfLink: {
		"en": "The field {field} links a content type to itself, which keeps no links, so it cannot be written.",
		"fr": "Le champ {field} relie un type de contenu à lui-même et ne conserve aucun lien. Il ne peut donc pas être écrit.",
	},
	CodeValidationOwnerNotWritable: {
		"en": "The field {field} is set by the engine to the account that created the entry, so it cannot be written.",
		"fr": "Le champ {field} est renseigné par le moteur avec le compte qui a créé l'entrée. Il ne peut donc pas être écrit.",
	},
	CodeValidationOrganizationNotWritable: {
		"en": "The field {field} is set by the engine to the organization of the account that created the entry, so it cannot be written.",
		"fr": "Le champ {field} est renseigné par le moteur avec la structure à laquelle appartient le compte qui a créé l'entrée. Il ne peut donc pas être écrit.",
	},
	CodeValidationStatusNotWritable: {
		"en": "Only the site's staff can publish an entry or change its status, so the field {field} cannot be written.",
		"fr": "Seule l'équipe du site peut publier une entrée ou changer son statut. Le champ {field} ne peut donc pas être écrit.",
	},
	CodeValidationStatusNotUpdatable: {
		"en": "An update does not change an entry's status, so the field {field} must hold the status the entry has or be left out. Send PUT to the entry's /publish or /unpublish route to change it.",
		"fr": "Une mise à jour ne change pas le statut d'une entrée. Le champ {field} doit donc contenir son statut actuel ou être omis. Pour le changer, envoyez un PUT à la route /publish ou /unpublish de l'entrée.",
	},

	// Schema Validation
	CodeSchemaValidationEmail: {
		"en": "The field {field} must be a valid email address.",
		"fr": "Le champ {field} doit être une adresse email valide.",
	},
	CodeSchemaValidationURL: {
		"en": "The field {field} must be a valid URL.",
		"fr": "Le champ {field} doit être une URL valide.",
	},
	CodeSchemaValidationRegex: {
		"en": "The field {field} does not match the required pattern.",
		"fr": "Le champ {field} ne correspond pas au motif requis.",
	},
	CodeSchemaValidationEnum: {
		"en": "The field {field} must be one of: {values}.",
		"fr": "Le champ {field} doit être l'une des valeurs suivantes : {values}.",
	},
	CodeSchemaValidationMin: {
		"en": "The field {field} must be at least {min}.",
		"fr": "Le champ {field} doit être au moins {min}.",
	},
	CodeSchemaValidationMax: {
		"en": "The field {field} must not exceed {max}.",
		"fr": "Le champ {field} ne doit pas dépasser {max}.",
	},
	CodeSchemaValidationRequiredWith: {
		"en": "The field {field} is required when {other} is present.",
		"fr": "Le champ {field} est obligatoire lorsque {other} est présent.",
	},
	CodeSchemaValidationRequiredIf: {
		"en": "The field {field} is required when {other} is one of: {values}.",
		"fr": "Le champ {field} est obligatoire lorsque {other} vaut l'une des valeurs suivantes : {values}.",
	},
	CodeSchemaValidationLtField: {
		"en": "The field {field} must be less than {other}.",
		"fr": "Le champ {field} doit être inférieur à {other}.",
	},
	CodeSchemaValidationGtField: {
		"en": "The field {field} must be greater than {other}.",
		"fr": "Le champ {field} doit être supérieur à {other}.",
	},
	CodeSchemaValidationLteField: {
		"en": "The field {field} must be less than or equal to {other}.",
		"fr": "Le champ {field} doit être inférieur ou égal à {other}.",
	},
	CodeSchemaValidationGteField: {
		"en": "The field {field} must be greater than or equal to {other}.",
		"fr": "Le champ {field} doit être supérieur ou égal à {other}.",
	},
	CodeSchemaValidationRange: {
		"en": "The field {field} must be between {min} and {max}.",
		"fr": "Le champ {field} doit être compris entre {min} et {max}.",
	},
	CodeSchemaValidationCustom: {
		"en": "The field {field} failed custom validation: {error}.",
		"fr": "Le champ {field} n'a pas passé la validation personnalisée : {error}.",
	},
	CodeSchemaValidationCrossField: {
		"en": "Cross-field validation failed: {rule}.",
		"fr": "La validation inter-champs a échoué : {rule}.",
	},
	CodeSchemaValidationPrecision: {
		"en": "The field {field} has a precision of {precision} and a scale of {scale}, so it cannot hold this value.",
		"fr": "Le champ {field} a une précision de {precision} et une échelle de {scale} : il ne peut pas contenir cette valeur.",
	},
	CodeSchemaValidationReadOnly: {
		"en": "The field {field} cannot change once the entry exists.",
		"fr": "Le champ {field} ne peut plus changer une fois l'entrée créée.",
	},
	CodeSchemaValidationSlug: {
		"en": "The field {field} must hold lowercase letters and digits joined by single hyphens.",
		"fr": "Le champ {field} doit contenir des lettres minuscules et des chiffres séparés par un seul trait d'union.",
	},
}

// Known reports whether the catalog holds a message for code.
func Known(code Code) bool {
	_, ok := translations[code]
	return ok
}

// Load returns the best available translation for the given code and locale,
// walking the fallback chain (e.g. fr-CA -> fr -> en). Returns the raw code
// string when no translation exists.
func Load(code Code, loc Locale) string {
	entries, ok := translations[code]
	if !ok {
		return string(code)
	}

	primary := loc.Primary()
	chain := fallbackChain[primary]
	if chain == nil {
		chain = []string{primary, "en"}
	}

	for _, lang := range chain {
		if msg, ok := entries[lang]; ok {
			return msg
		}
	}

	return "An error occurred."
}
