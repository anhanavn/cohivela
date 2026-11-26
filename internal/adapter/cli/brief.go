package cli

func briefGet(c *cmd, args []string) error {
	pos, err := newFlags("brief").parse(args, 1)
	if err != nil {
		return err
	}
	id, err := parseID("cli.brief", "task_id", pos[0])
	if err != nil {
		return err
	}
	d, err := c.backend().getBrief(c.ctx, id)
	if err != nil {
		return err
	}
	return emit(c, d, briefText)
}
