package api

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"connectrpc.com/connect"

	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// Tenant scoping. A Colony is hiveD's tenant boundary (docs/PROJECT.md §3,
// ADR-0002), and every colony-scoped read and write is resolved through
// scopeColony so the boundary is enforced in exactly one place.
//
//   - Principal bound to a Colony (Principal.Colony != ""): an empty
//     requested colony defaults to the principal's own; any other colony is
//     refused with PermissionDenied. This rule makes real tokens carrying a
//     colony claim enforce isolation without further handler changes.
//   - Unscoped principal (Principal.Colony == "", e.g. the M0/M1 dev stub):
//     the caller must name a colony explicitly. An empty colony is
//     rejected with InvalidArgument instead of meaning "every colony", so no
//     request can return or watch more than one tenant's resources.
//   - No principal on the context: Unauthenticated. The interceptor always
//     attaches one, so this only fires for a handler wired without it, and
//     then it fails closed.

// scopeColony resolves the colony a request may act on. requested is what
// the caller asked for, which may be empty.
func scopeColony(ctx context.Context, requested string) (string, error) {
	p, ok := identity.PrincipalFromContext(ctx)
	if !ok {
		return "", connect.NewError(connect.CodeUnauthenticated, errors.New("api: no authenticated principal"))
	}
	if p.Colony != "" {
		if requested == "" {
			return p.Colony, nil
		}
		if requested != p.Colony {
			return "", connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("api: principal is not authorized for colony %q", requested))
		}
		return requested, nil
	}
	if requested == "" {
		return "", invalidArgument("api: colony is required")
	}
	if err := validateName("colony", requested); err != nil {
		return "", err
	}
	return requested, nil
}

// authorizeColonyName checks a hive-scoped Colony resource by its own name:
// a colony-bound principal may only see or change its own Colony.
func authorizeColonyName(ctx context.Context, name string) error {
	p, ok := identity.PrincipalFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("api: no authenticated principal"))
	}
	if p.Colony != "" && name != p.Colony {
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("api: principal is not authorized for colony %q", name))
	}
	return nil
}

// principalColony returns the colony the caller is bound to ("" when unscoped).
func principalColony(ctx context.Context) string {
	p, _ := identity.PrincipalFromContext(ctx)
	return p.Colony
}

// nameRE is a DNS-1123 subdomain (lowercase alphanumerics, '-' and '.',
// starting and ending alphanumeric). Names flow into URLs, CLI output, log
// lines and, later, Cell/Kubernetes object names, so the Keeper refuses
// anything outside this set rather than having to escape it everywhere.
var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

const maxNameLen = 253

func validateName(field, v string) error {
	if len(v) > maxNameLen || !nameRE.MatchString(v) {
		return invalidArgument(fmt.Sprintf("api: %s %q is invalid: must be lowercase alphanumerics, '-' or '.', start and end alphanumeric, at most %d characters", field, v, maxNameLen))
	}
	return nil
}

// requireExists fails a write whose reference does not resolve: a missing
// referenced resource is FailedPrecondition (the request is well-formed but
// the system is not in a state to accept it).
func requireExists(ctx context.Context, rs store.ResourceStore, kind, colony, name, field string) error {
	if _, err := rs.Get(ctx, kind, colony, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			where := ""
			if colony != "" {
				where = fmt.Sprintf(" in colony %q", colony)
			}
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("api: %s references %s %q%s, which does not exist", field, kind, name, where))
		}
		return mapStoreErr(err)
	}
	return nil
}

// scopeColonyResource validates a colony-scoped resource's metadata on
// Apply: resolves its colony through scopeColony, checks the name, and
// requires the Colony to exist.
func scopeColonyResource(ctx context.Context, rs store.ResourceStore, r *store.Resource) error {
	colony, err := scopeColony(ctx, r.Colony)
	if err != nil {
		return err
	}
	r.Colony = colony
	if err := validateName("metadata.name", r.Name); err != nil {
		return err
	}
	return requireExists(ctx, rs, "Colony", "", colony, "metadata.colony")
}

// scopeListOptions applies scopeColony to a List/Watch request.
func scopeListOptions(ctx context.Context, opts store.ListOptions) (store.ListOptions, error) {
	colony, err := scopeColony(ctx, opts.Colony)
	if err != nil {
		return opts, err
	}
	opts.Colony = colony
	return opts, nil
}
