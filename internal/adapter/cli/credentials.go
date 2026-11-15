package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

func principalDisable(c *cmd, args []string) error {
	f := newFlags("principal disable")
	reason := f.String("reason", "", "why")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("principal disable", map[string]string{"reason": *reason}); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	id, err := c.principalID(s, actor, pos[0])
	if err != nil {
		return err
	}
	key := c.key()
	p, err := s.Tenancy.DisablePrincipal(c.ctx, actor, tenancy.DisablePrincipalInput{PrincipalID: id, Reason: *reason, IdempotencyKey: key})
	if err != nil {
		return err
	}
	return c.print(wire.NewPrincipal(p, key), func(w io.Writer) { fmt.Fprintf(w, "principal %s disabled\n", p.Handle) })
}

func identityLink(c *cmd, args []string) error {
	f := newFlags("identity link")
	issuer := f.String("issuer", "", "OIDC issuer URL")
	subject := f.String("subject", "", "the sub claim")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("identity link", map[string]string{"issuer": *issuer, "subject": *subject}); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	id, err := c.principalID(s, actor, pos[0])
	if err != nil {
		return err
	}
	key := c.key()
	i, err := s.Tenancy.LinkIdentity(c.ctx, actor, tenancy.LinkIdentityInput{PrincipalID: id, Issuer: *issuer, Subject: *subject, IdempotencyKey: key})
	if err != nil {
		return err
	}
	return c.print(wire.NewIdentity(i, key), func(w io.Writer) {
		fmt.Fprintf(w, "%s linked to %s %s\n", pos[0], escape(i.Issuer), escape(i.Subject))
	})
}

// parseLifetime reads "90d" or a Go duration such as "720h". Day counts
// above 365 are refused here, before they could overflow a duration.
func parseLifetime(v string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(days)
		if err == nil && n > 365 {
			return 0, errs.InvalidField("cli.token", "expires_in", "max_365_days")
		}
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	} else if d, err := time.ParseDuration(v); err == nil {
		return d, nil
	}
	return 0, errs.InvalidField("cli.token", "expires_in", "days_or_duration")
}

func tokenIssue(c *cmd, args []string) error {
	f := newFlags("token issue")
	label := f.String("label", "", "what the token is for")
	expires := f.String("expires-in", "", "lifetime, e.g. 90d (default 90d, 1 to 365 days)")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("token issue", map[string]string{"label": *label}); err != nil {
		return err
	}
	in := tenancy.IssueTokenInput{Label: *label}
	if *expires != "" {
		if in.ExpiresIn, err = parseLifetime(*expires); err != nil {
			return err
		}
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	if in.PrincipalID, err = c.principalID(s, actor, pos[0]); err != nil {
		return err
	}
	in.IdempotencyKey = c.key()
	t, err := s.Tenancy.IssueToken(c.ctx, actor, in)
	if err != nil {
		return err
	}
	return c.print(wire.NewIssuedToken(t, in.IdempotencyKey), func(w io.Writer) {
		fmt.Fprintf(w, "token %s for %s, expires %s\n", t.ID, pos[0], t.ExpiresAt.Format(time.RFC3339))
		if t.SecretShown {
			fmt.Fprintf(w, "secret (shown once; give it to the agent as COHIVELA_TOKEN): %s\n", t.Secret)
		} else {
			fmt.Fprintln(w, "the secret was shown when the token was first issued and cannot be shown again; revoke it and issue a new one if it was lost")
		}
	})
}

func tokenList(c *cmd, args []string) error {
	if _, err := newFlags("token list").parse(args, 0); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	ts, err := s.Tenancy.ListTokens(c.ctx, actor)
	if err != nil {
		return err
	}
	return c.print(wire.NewTokens(ts), func(w io.Writer) {
		for _, t := range ts {
			state := "active"
			if t.Revocation != nil {
				state = "revoked"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\texpires %s\t%s\n", t.ID, t.HolderKind, state, t.ExpiresAt.Format("2006-01-02"), escape(t.Label))
		}
	})
}

func tokenRevoke(c *cmd, args []string) error {
	pos, err := newFlags("token revoke").parse(args, 1)
	if err != nil {
		return err
	}
	id, err := parseID("cli.token", "token_id", pos[0])
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	r, err := s.Tenancy.RevokeToken(c.ctx, actor, id)
	if err != nil {
		return err
	}
	return c.print(wire.NewRevocation(r), func(w io.Writer) {
		fmt.Fprintf(w, "token %s revoked at %s\n", r.TokenID, r.RevokedAt.Format(time.RFC3339))
	})
}

// escape replaces control characters, except newline and tab, so text from a
// principal cannot rewrite the terminal (09 §9.6).
func escape(s string) string {
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || (r >= 0x7f && r < 0xa0) {
			return '?'
		}
		return r
	}, s)
}
