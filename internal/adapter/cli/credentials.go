package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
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
	d, err := c.backend().disablePrincipal(c.ctx, pos[0], c.key, wire.DisablePrincipalRequest{Reason: *reason})
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, p wire.PrincipalDoc) { fmt.Fprintf(w, "principal %s disabled\n", escape(p.Handle)) })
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
	d, err := c.backend().linkIdentity(c.ctx, pos[0], c.key, wire.LinkIdentityRequest{Issuer: *issuer, Subject: *subject})
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, i wire.Identity) {
		fmt.Fprintf(w, "%s linked to %s %s\n", escape(pos[0]), escape(i.Issuer), escape(i.Subject))
	})
}

// parseLifetime reads "90d" or a Go duration such as "720h" with the parser the
// HTTP adapter shares (adapter/wire), so that the two cannot differ (09 §9.4).
func parseLifetime(v string) (time.Duration, error) { return wire.ParseLifetime("cli.token", v) }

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
	in := wire.IssueTokenRequest{Holder: pos[0], Label: *label}
	if *expires != "" {
		// Checked here, before anything is resolved or sent; the backend takes the text.
		if _, err = parseLifetime(*expires); err != nil {
			return err
		}
		in.ExpiresIn = expires
	}
	d, err := c.backend().issueToken(c.ctx, c.key, in)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, t wire.IssuedToken) {
		fmt.Fprintf(w, "token %s for %s, expires %s\n", t.ID, escape(pos[0]), t.ExpiresAt.Format(time.RFC3339))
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
	d, err := c.backend().listTokens(c.ctx)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, ts wire.Tokens) {
		for _, t := range ts.Tokens {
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
	d, err := c.backend().revokeToken(c.ctx, id)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, r wire.RevocationDoc) {
		fmt.Fprintf(w, "token %s revoked at %s\n", r.TokenID, r.RevokedAt.Format(time.RFC3339))
	})
}
