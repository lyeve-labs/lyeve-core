package compliance

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// The addresses an erasure reaches
//
// A plugin keeps a person's rows under an address: where it sent mail, or
// what a form posted. One account can hold several. It signs in with one, its
// identity provider may assert another, and every identity linked to it
// brings its own. The erasure resolves them all at the start of each run,
// from the rows as they stand then, and hands them to every eraser on the
// context. Nothing keeps them past the run: an address kept for a retry would
// reach whoever holds it by then.

// SubjectAddressFunc returns the addresses a plugin keeps for one account,
// such as the address of each identity linked to it. host is scoped as it is
// for SubjectEraseFunc.
type SubjectAddressFunc func(ctx context.Context, host core.Host, accountID string) ([]string, error)

// SubjectHolderFunc returns the accounts of tenant whose rows in a plugin's
// tables hold address, each with the addresses it holds there. It may return
// more than match, such as every row the column's collation folds to
// address: the resolver keeps an account only where SameAddress confirms one
// of its addresses and its tenant is tenant. An empty tenant asks for the
// accounts of every tenant, each under its own. The legal hold check asks
// that, because an erasure by address reaches the rows in all of them, and so
// does the resolver of an erasure, because a held account can leave rows in a
// tenant it only visited. The answer then names an account already erased too,
// where rows under the address are left.
type SubjectHolderFunc func(ctx context.Context, host core.Host, tenant, address string) ([]SubjectAccount, error)

// SubjectNameFunc returns further names a legal hold can know the subject of
// identifier by, beside their account ids and addresses, such as the id of a
// directory record that the audit log names. It is asked for the identifier
// the request named and for the id of each account that stands for, and
// SubjectAddresses reads the subject's addresses from ctx. An address another
// account shares is among them there, because the hold check runs before the
// erasure leaves it out. So it returns only rows that are the subject's or
// nobody's, never one that names another account.
//
// It never calls CheckSubjectHolds, which asks for these names and would not
// end.
type SubjectNameFunc func(ctx context.Context, host core.Host, identifier string) ([]string, error)

// SubjectHolderResolver names the accounts of one tenant that hold an address.
// ResolveSubjectAddresses asks every one among its erasers, the engine's
// account eraser and each declared set with Holders, before it lets an
// address read from an account reach anything.
type SubjectHolderResolver interface {
	AddressHolders(ctx context.Context, tenant, address string) ([]SubjectAccount, error)
}

// SubjectAddress is one address an erasure or export reaches, and the tenant it is reached in.
// Tenant is empty for the identifier the caller named, which keeps its reach.
type SubjectAddress struct{ Address, Tenant string }

// SubjectAccount is one account an identifier names: its id, its home tenant
// (core.DefaultTenantSlug for an account of the install), the addresses its
// record holds and when it was created.
type SubjectAccount struct {
	ID, Tenant string
	Addresses  []string
	Created    time.Time
}

// SubjectAccountResolver is the engine's account eraser, which names the
// accounts an identifier resolves to. ResolveSubjectAddresses reads it from
// the erasers it is handed.
type SubjectAccountResolver interface {
	SubjectAccounts(ctx context.Context, identifier string) ([]SubjectAccount, error)
}

// SubjectMembershipResolver is a SubjectAccountResolver that also knows the
// tenants an account may act in beside its home. A person leaves rows there
// under their account id. Only an export asks it, to name the tenants it did
// not read. An erasure follows the account id into every tenant without it.
type SubjectMembershipResolver interface {
	SubjectMemberships(ctx context.Context, accountID string) ([]string, error)
}

// SubjectAccounts returns the unerased accounts identifier names, each with
// the addresses its record holds in email and provider_email. An identifier
// names an account by its id, or by an address the account holds in either
// column, matched as SameAddress matches. A disabled account is found,
// because the erasure's own sign-out disables it.
func SubjectAccounts(ctx context.Context, host core.Host, identifier string) ([]SubjectAccount, error) {
	d := host.Dialect()
	notErased := "0"
	if d == "postgres" {
		notErased = "false"
	}
	where, args := "("+AddressCandidates("email", 1)+" OR "+AddressCandidates("provider_email", 1)+")", AddressForms(identifier)
	id, perr := uuid.Parse(identifier)
	byID := perr == nil
	if byID {
		where, args = "id = $1", []any{id}
	}
	rows, err := host.Querier(ctx).Query(ctx,
		// lyeve:cross-tenant sys_users an erasure follows one person across every tenant: the admin DSAR routes name the subject by account id or by address and require super_admin, and the self-service erasure names only the caller's own account, by id
		`SELECT id, email, provider_email, tenant_id, created_at FROM sys_users WHERE `+where+` AND anonymized = `+notErased, args...)
	if err != nil {
		return nil, fmt.Errorf("resolve subject accounts: %w", err)
	}
	defer rows.Close()
	var accounts []SubjectAccount
	for rows.Next() {
		var account uuid.UUID
		var email, tenant string
		var provider sql.NullString
		var created time.Time
		if err := rows.Scan(core.ScanUUID(d, &account), &email, &provider, &tenant, &created); err != nil {
			return nil, fmt.Errorf("resolve subject accounts: %w", err)
		}
		if !byID && !SameAddress(email, identifier) && !SameAddress(provider.String, identifier) {
			continue
		}
		if tenant == "" {
			tenant = core.DefaultTenantSlug
		}
		accounts = append(accounts, SubjectAccount{ID: account.String(), Tenant: tenant, Addresses: []string{email, provider.String}, Created: created})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve subject accounts: %w", err)
	}
	return accounts, nil
}

// AddressHolders returns the unerased accounts of tenant whose email or
// provider_email may be address, selected as SubjectAccounts selects them.
// An account of the install keeps an empty tenant_id and is read as
// core.DefaultTenantSlug's.
func AddressHolders(ctx context.Context, host core.Host, tenant, address string) ([]SubjectAccount, error) {
	d := host.Dialect()
	notErased := "0"
	if d == "postgres" {
		notErased = "false"
	}
	unset := tenant
	if tenant == core.DefaultTenantSlug {
		unset = ""
	}
	args := append(AddressForms(address), tenant, unset)
	rows, err := host.Querier(ctx).Query(ctx,
		`SELECT id, email, provider_email, tenant_id FROM sys_users WHERE (`+AddressCandidates("email", 1)+` OR `+AddressCandidates("provider_email", 1)+
			`) AND (tenant_id = $4 OR tenant_id = $5) AND anonymized = `+notErased, args...)
	if err != nil {
		return nil, fmt.Errorf("resolve address holders: %w", err)
	}
	defer rows.Close()
	var accounts []SubjectAccount
	for rows.Next() {
		var account uuid.UUID
		var email, held string
		var provider sql.NullString
		if err := rows.Scan(core.ScanUUID(d, &account), &email, &provider, &held); err != nil {
			return nil, fmt.Errorf("resolve address holders: %w", err)
		}
		if held == "" {
			held = core.DefaultTenantSlug
		}
		accounts = append(accounts, SubjectAccount{ID: account.String(), Tenant: held, Addresses: []string{email, provider.String}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve address holders: %w", err)
	}
	return accounts, nil
}

type subjectAddressesKey struct{}

// ResolveSubjectAddresses returns ctx carrying the addresses of the subject
// identifier names, which SubjectAddresses reads. The identifier itself,
// unless it is an account id, keeps the reach the caller gave it. Every other
// address comes from an account a SubjectAccountResolver among erasers
// resolves it to: the account's own two, and those every declared
// SubjectErasure.Addresses holds for it. The account's tenant controls those,
// through its identity provider or its admins, so each is reached in that
// tenant only. Each run that reads them resolves them again, and an error
// leaves the set unknown, so the run must not go ahead.
//
// Of those, only a value core.ValidEmail accepts is kept. An identity provider
// can assert any text as an address and nothing checks it on the way in, so a
// value shaped like another account's id would otherwise reach the rows that
// name that account.
//
// Nor is an address kept that another account in the same tenant holds, by
// its own record or by a SubjectHolderResolver among erasers, under
// SameAddress. Account uniqueness compares bytes, so two accounts can hold one
// address composed and decomposed, and an identity provider can assert
// another account's address. Either account's rows under it would reach the
// other's.
//
// A person can also act in a tenant their account does not belong to, and
// nothing records which tenants they visited. So an address is left out too
// while a legal hold covers an account of any tenant that holds it, because a
// hold keeps what the person left wherever it is. Without a hold, an account
// of another tenant does not share the address. The engine asks nothing about
// such holds for an export: it destroys nothing, and an address missing from
// it would tell the subject of a hold on somebody else.
//
// What is dropped is logged once per run for each reason, as a count. The
// counts of shared addresses and of those a hold keeps also ride on ctx: rows
// under them stay, so the run reports itself unfinished.
func ResolveSubjectAddresses(ctx context.Context, identifier string, erasers []SubjectEraser) (context.Context, error) {
	return resolveSubjectAddresses(ctx, identifier, erasers, true)
}

// resolveSubjectAddresses is ResolveSubjectAddresses for an erasure, and for
// an export with erasing false.
func resolveSubjectAddresses(ctx context.Context, identifier string, erasers []SubjectEraser, erasing bool) (context.Context, error) {
	accounts, set, dropped, err := subjectReach(ctx, identifier, erasers)
	if err != nil {
		return ctx, err
	}
	if len(dropped) > 0 {
		slog.WarnContext(ctx, "subject_addresses_dropped", "count", len(dropped), "reason", "not an email address")
	}
	set, shared, awaiting, err := dropShared(ctx, set, accounts, erasers, erasing)
	if err != nil {
		return ctx, err
	}
	if shared > 0 {
		slog.WarnContext(ctx, "subject_addresses_dropped", "count", shared, "reason", "held by another account")
	}
	if awaiting > 0 {
		// The held account can be another tenant's, so the line goes under no
		// tenant.
		slog.WarnContext(core.LogContextWithoutTenant(ctx), "subject_addresses_dropped", "count", awaiting, "reason", "a legal hold covers another account that holds it")
	}
	ctx = context.WithValue(ctx, subjectAddressesSharedKey{}, shared)
	ctx = context.WithValue(ctx, subjectAddressesAwaitingKey{}, awaiting)
	ctx = context.WithValue(ctx, requestTenantKey{}, core.TenantIDFromCtx(ctx))
	if !erasing {
		ctx = context.WithValue(ctx, subjectTenantsKey{}, tenantsOf(ctx, identifier, accounts, erasers))
	}
	return context.WithValue(ctx, subjectAddressesKey{}, set), nil
}

// checkSubjectAddresses reads what ResolveSubjectAddresses reads for an
// erasure, and answers only whether it could be read.
func checkSubjectAddresses(ctx context.Context, identifier string, erasers []SubjectEraser) error {
	accounts, set, _, err := subjectReach(ctx, identifier, erasers)
	if err != nil {
		return err
	}
	_, _, _, err = dropShared(ctx, set, accounts, erasers, true)
	return err
}

// subjectReach returns the accounts identifier names, every address it and
// they stand for before the shared ones are left out, and the values it
// dropped because core.ValidEmail refuses them.
func subjectReach(ctx context.Context, identifier string, erasers []SubjectEraser) (accounts []SubjectAccount, set []SubjectAddress, dropped []string, err error) {
	add := func(tenant string, addresses []string) {
		for _, a := range addresses {
			if a != "" && tenant != "" && !core.ValidEmail(a) {
				dropped = append(dropped, a)
				continue
			}
			if a == "" || slices.ContainsFunc(set, func(held SubjectAddress) bool {
				return (held.Tenant == "" || held.Tenant == tenant) && SameAddress(held.Address, a)
			}) {
				continue
			}
			set = append(set, SubjectAddress{Address: a, Tenant: tenant})
		}
	}
	if _, err := uuid.Parse(identifier); err != nil {
		add("", []string{identifier})
	}
	for _, e := range erasers {
		if r, ok := e.(SubjectAccountResolver); ok {
			found, err := r.SubjectAccounts(ctx, identifier)
			if err != nil {
				return nil, nil, nil, err
			}
			accounts = append(accounts, found...)
		}
	}
	for _, a := range accounts {
		add(a.Tenant, a.Addresses)
	}
	for _, e := range erasers {
		d, ok := e.(*DeclaredEraser)
		if !ok {
			continue
		}
		for _, a := range accounts {
			addresses, err := d.accountAddresses(ctx, a.ID)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s subject addresses: %w", d.name, err)
			}
			add(a.Tenant, addresses)
		}
	}
	return accounts, set, dropped, nil
}

// subjectNames returns every name a legal hold can know the subject by: the
// identifier, the id of each account it names, and each address those
// accounts hold. An address a plugin keeps for an account, such as the one a
// linked identity asserts, names that account too, because the plugin's
// eraser reaches the account's rows by it. An address another account shares
// is among them although the erasure leaves its rows, because the subject's
// own record holds it and is erased. So is a value with an at sign that
// core.ValidEmail refuses: no row is reached by it, but the record that holds
// it is erased. A value without one may be another account's id. A declared
// set adds the names only its plugin knows (see SubjectErasure.Names).
//
// A hold may spell an address composed or decomposed, so each is named in the
// forms AddressForms gives.
func subjectNames(ctx context.Context, identifier string, erasers []SubjectEraser) ([]string, error) {
	names := []string{identifier}
	add := func(name string) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	subjects := []string{identifier}
	for _, e := range erasers {
		d, ok := e.(*DeclaredEraser)
		if !ok || !strings.Contains(identifier, "@") {
			continue
		}
		holders, err := d.AddressHolders(ctx, "", identifier)
		if err != nil {
			return nil, fmt.Errorf("%s address holders: %w", d.name, err)
		}
		for _, h := range holders {
			if slices.ContainsFunc(h.Addresses, func(a string) bool { return SameAddress(a, identifier) }) {
				// An account already erased resolves to no account below, so
				// its id is added here.
				add(h.ID)
				subjects = append(subjects, h.ID)
			}
		}
	}
	for _, subject := range subjects {
		accounts, set, dropped, err := subjectReach(ctx, subject, erasers)
		if err != nil {
			return nil, err
		}
		asked := []string{subject}
		for _, a := range accounts {
			add(a.ID)
			if a.ID != subject {
				asked = append(asked, a.ID)
			}
		}
		reached := context.WithValue(ctx, subjectAddressesKey{}, set)
		for _, e := range erasers {
			d, ok := e.(*DeclaredEraser)
			if !ok {
				continue
			}
			for _, asked := range asked {
				held, err := d.heldNames(reached, asked)
				if err != nil {
					return nil, fmt.Errorf("%s subject names: %w", d.name, err)
				}
				for _, name := range held {
					add(name)
				}
			}
		}
		if _, err := uuid.Parse(subject); err == nil && len(accounts) == 0 {
			// An account already erased can have rows left in a plugin, and
			// the plugin's eraser reaches them by the account's id.
			for _, e := range erasers {
				d, ok := e.(*DeclaredEraser)
				if !ok {
					continue
				}
				left, err := d.accountAddresses(ctx, subject)
				if err != nil {
					return nil, fmt.Errorf("%s subject addresses: %w", d.name, err)
				}
				dropped = append(dropped, left...)
			}
		}
		for _, a := range dropped {
			if strings.Contains(a, "@") {
				set = append(set, SubjectAddress{Address: a})
			}
		}
		for _, a := range set {
			for _, form := range AddressForms(a.Address) {
				add(form.(string))
			}
		}
	}
	return names, nil
}

type subjectAddressesSharedKey struct{}

// sharedSubjectAddresses returns how many of the subject's addresses
// ResolveSubjectAddresses left out of ctx because another account of the same
// tenant holds them.
func sharedSubjectAddresses(ctx context.Context) int {
	n, _ := ctx.Value(subjectAddressesSharedKey{}).(int)
	return n
}

type subjectAddressesAwaitingKey struct{}

// subjectAddressesAwaitingHold returns how many of the subject's addresses
// ResolveSubjectAddresses left out of ctx only because a legal hold covers
// another account that holds them.
func subjectAddressesAwaitingHold(ctx context.Context) int {
	n, _ := ctx.Value(subjectAddressesAwaitingKey{}).(int)
	return n
}

// ErasureAwaitsHold reports whether the erasure that runs on ctx keeps rows
// only until a legal hold on another account ends (see
// ErrErasureAwaitsHold). The subject's account is then left for the repeat,
// so an eraser that records which rows an erasure keeps for good records none.
func ErasureAwaitsHold(ctx context.Context) bool { return subjectAddressesAwaitingHold(ctx) > 0 }

// dropShared returns set without each address read from an account that
// somebody else's data keeps, and how many it left out. An address is shared
// when an account outside accounts holds it in the same tenant. For an erasure
// it is awaiting when only a legal hold on such an account, of any tenant,
// keeps it: the rows can go once the hold ends, which no shared address can
// say. So an account a plugin names although it is erased already shares
// nothing with an erasure, and only a hold on it keeps the address. The
// identifier the caller named has no tenant and keeps its reach.
func dropShared(ctx context.Context, set []SubjectAddress, accounts []SubjectAccount, erasers []SubjectEraser, erasing bool) (kept []SubjectAddress, shared, awaiting int, err error) {
	var resolvers []SubjectHolderResolver
	for _, e := range erasers {
		if r, ok := e.(SubjectHolderResolver); ok {
			resolvers = append(resolvers, r)
		}
	}
	subject := func(id string) bool {
		return slices.ContainsFunc(accounts, func(a SubjectAccount) bool { return a.ID == canonicalSubject(id) })
	}
	// Several plugins can name one account, and one account can hold several
	// of the addresses, so each is asked about once.
	underHold := map[string]bool{}
	for _, a := range set {
		held := false
		for _, r := range resolvers {
			if a.Tenant == "" || held {
				break
			}
			holders, err := r.AddressHolders(ctx, a.Tenant, a.Address)
			if err != nil {
				return nil, 0, 0, fmt.Errorf("subject address holders: %w", err)
			}
			_, unerasedOnly := r.(SubjectAccountResolver)
			for _, h := range holders {
				if h.Tenant != a.Tenant || subject(h.ID) || !slices.ContainsFunc(h.Addresses, func(held string) bool { return SameAddress(held, a.Address) }) {
					continue
				}
				if erasing && !unerasedOnly {
					found, err := accountFound(ctx, h.ID, erasers)
					if err != nil {
						return nil, 0, 0, err
					}
					if !found {
						continue
					}
				}
				held = true
				break
			}
		}
		if held {
			shared++
			continue
		}
		if erasing && a.Tenant != "" {
			waits, err := heldByAnother(ctx, a.Address, subject, underHold, erasers)
			if err != nil {
				return nil, 0, 0, err
			}
			if waits {
				awaiting++
				continue
			}
		}
		kept = append(kept, a)
	}
	return kept, shared, awaiting, nil
}

// accountFound reports whether id names an account that is not erased.
func accountFound(ctx context.Context, id string, erasers []SubjectEraser) (bool, error) {
	for _, e := range erasers {
		if r, ok := e.(SubjectAccountResolver); ok {
			found, err := r.SubjectAccounts(ctx, id)
			if err != nil {
				return false, fmt.Errorf("subject address holders: %w", err)
			}
			if len(found) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// heldByAnother reports whether a legal hold covers an account of any tenant
// that holds address and is not the subject's. underHold keeps the answer for
// each account asked about.
func heldByAnother(ctx context.Context, address string, subject func(id string) bool, underHold map[string]bool, erasers []SubjectEraser) (bool, error) {
	if RegisteredHoldChecker() == nil {
		return false, nil
	}
	for _, e := range erasers {
		var holders []SubjectAccount
		var err error
		switch r := e.(type) {
		case *DeclaredEraser:
			holders, err = r.AddressHolders(ctx, "", address)
		case SubjectAccountResolver:
			holders, err = r.SubjectAccounts(ctx, address)
		}
		if err != nil {
			return false, fmt.Errorf("subject address holders: %w", err)
		}
		for _, h := range holders {
			if subject(h.ID) || !slices.ContainsFunc(h.Addresses, func(held string) bool { return SameAddress(held, address) }) {
				continue
			}
			held, asked := underHold[h.ID]
			if !asked {
				holds, err := CheckSubjectHolds(ctx, h.ID)
				if err != nil {
					return false, err
				}
				held = len(holds) > 0
				underHold[h.ID] = held
			}
			if held {
				return true, nil
			}
		}
	}
	return false, nil
}

type requestTenantKey struct{}

// RequestTenant returns the tenant the request that resolved the subject's
// addresses runs in. An address no account holds reaches that tenant only. A
// sweep binds each run to its own tenant, and an exporter that read the run's
// tenant there listed such an address in every tenant, while the erasure of
// the same request reached one. A context no run resolved answers with its
// own tenant.
func RequestTenant(ctx context.Context) string {
	if tenant, ok := ctx.Value(requestTenantKey{}).(string); ok {
		return tenant
	}
	return core.TenantIDFromCtx(ctx)
}

// SubjectAddresses returns the addresses of the subject identifier names, as
// ResolveSubjectAddresses put them on ctx, each with the tenant it is reached
// in. An eraser matches its address-keyed rows against each of them instead
// of looking the account up itself. A context no erasure run resolved, such
// as a test calling a store directly, carries none, and the identifier then
// stands for itself unless it is an account id.
func SubjectAddresses(ctx context.Context, identifier string) []SubjectAddress {
	if set, ok := ctx.Value(subjectAddressesKey{}).([]SubjectAddress); ok {
		return slices.Clone(set)
	}
	if _, err := uuid.Parse(identifier); err == nil {
		return nil
	}
	return []SubjectAddress{{Address: identifier}}
}

// canonicalSubject spells an account id as the account records hold it, so
// every eraser and the account eraser name the same account. An id in upper
// case, in braces, with a urn:uuid: prefix or without hyphens otherwise
// reached the plugins' rows through the parsed id while the account eraser,
// which compares the text, found no account and erased nothing. Any other
// identifier is returned as given.
func canonicalSubject(identifier string) string {
	if id, err := uuid.Parse(identifier); err == nil {
		return id.String()
	}
	return identifier
}
