package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/spf13/cobra"

	"github.com/alternayte/sayso/internal/localpass"
)

func loginCmd() *cobra.Command {
	var instance string
	c := &cobra.Command{
		Use:   "login",
		Short: "Sign the CLI in to a Sayso instance and install the sayso-review skill",
		RunE: func(c *cobra.Command, _ []string) error {
			if instance == "" {
				instance = os.Getenv("SAYSO_URL")
			}
			if instance == "" {
				return errors.New("give the instance with --url")
			}
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt)
			defer stop()
			creds, err := localpass.Login(ctx, instance, c.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := localpass.SaveCredentials(creds); err != nil {
				return err
			}
			out := c.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Signed in as %s.\n", creds.Login)
			wrote, err := localpass.InstallSkill()
			if err != nil {
				return err
			}
			for _, p := range wrote {
				_, _ = fmt.Fprintf(out, "Installed the %s skill: %s\n", localpass.SkillName, p)
			}
			return nil
		},
	}
	c.Flags().StringVar(&instance, "url", "", "the URL of the Sayso instance, as people open it in the browser")
	return c
}

func reviewCmd() *cobra.Command {
	var local, early, wait bool
	var repository, title string
	c := &cobra.Command{
		Use:   "review",
		Short: "Review the working tree before a push: --local for the local pack, --early for an early review",
		Long: "sayso review --local writes the local pack of the working tree for the local pass of a coding agent.\n" +
			"sayso review --early starts an early review of the working tree on the instance and returns at once.\n" +
			"sayso review status shows the state of the early review and whether a push reuses it.",
		RunE: func(c *cobra.Command, _ []string) error {
			if local == early {
				return errors.New("give --local or --early, or run sayso review status")
			}
			r, err := newReview(repository, c)
			if err != nil {
				return err
			}
			if local {
				return r.Local(c.Context())
			}
			return r.Early(c.Context(), title)
		},
	}
	c.Flags().BoolVar(&local, "local", false, "write the local pack for the local pass")
	c.Flags().BoolVar(&early, "early", false, "start an early review of the working tree")
	c.Flags().StringVar(&title, "title", "", "the title of the early review; default the newest commit subject")
	c.PersistentFlags().StringVar(&repository, "repository", "", "owner/name; default the remote origin")
	status := &cobra.Command{
		Use:   "status",
		Short: "Show the state of the early review of the branch and whether a push reuses it",
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := newReview(repository, c)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt)
			defer stop()
			return r.Status(ctx, wait)
		},
	}
	status.Flags().BoolVar(&wait, "wait", false, "wait for the result")
	c.AddCommand(status)
	return c
}

func newReview(repository string, c *cobra.Command) (*localpass.Review, error) {
	creds, err := localpass.LoadCredentials()
	if err != nil {
		return nil, err
	}
	// A new binary brings a new skill.
	if err := localpass.RefreshSkill(); err != nil {
		_, _ = fmt.Fprintf(c.ErrOrStderr(), "Warning: cannot update the %s skill: %v\n", localpass.SkillName, err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return &localpass.Review{Git: localpass.Git{Dir: dir}, Client: &localpass.Client{URL: creds.URL, Token: creds.Token}, Login: creds.Login,
		Out: c.OutOrStdout(), Repository: repository}, nil
}
