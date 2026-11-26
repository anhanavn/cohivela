package cli

// whoami is `cohivela whoami`: GET /me, the principal the credential belongs to, in
// the workspace of --workspace. It exists in remote mode only (09 §9.6); without
// COHIVELA_SERVER_URL the local backend answers with the missing variable, and the
// actor rule has already refused --as and COHIVELA_ACTOR, whatever the mode.
func whoami(c *cmd, args []string) error {
	if _, err := newFlags("whoami").parse(args, 0); err != nil {
		return err
	}
	d, err := c.backend().whoami(c.ctx)
	if err != nil {
		return err
	}
	return emit(c, d, whoamiText)
}
