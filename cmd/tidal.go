package cmd

import (
	"fmt"
	"os"

	"github.com/navidrome/navidrome/core/tidal"
	"github.com/spf13/cobra"
)

var (
	tidalClientID     string
	tidalClientSecret string
)

func init() {
	tidalLoginCmd.Flags().StringVar(&tidalClientID, "client-id", "", "Tidal OAuth client ID (default: built-in and public keys, like tidal_auth.py)")
	tidalLoginCmd.Flags().StringVar(&tidalClientSecret, "client-secret", "", "Tidal OAuth client secret (with --client-id)")
	tidalLoginCmd.MarkFlagsRequiredTogether("client-id", "client-secret")
	tidalRoot.AddCommand(tidalLoginCmd)
	tidalRoot.AddCommand(tidalStatusCmd)
	rootCmd.AddCommand(tidalRoot)
}

var (
	tidalRoot = &cobra.Command{
		Use:   "tidal",
		Short: "Manage the Tidal account used for streaming",
	}

	tidalLoginCmd = &cobra.Command{
		Use:   "login",
		Short: "Link a Tidal account (device login) and save its token",
		Long: `Links a Tidal account through Tidal's device login and appends the
credential to the token file ([Tidal] TokenFile, default <DataFolder>/tidal_token.json).
Run it again to add more accounts; requests are spread across all of them.
A running server picks up the new token without a restart.`,
		Run: func(cmd *cobra.Command, args []string) {
			ctx := cmd.Context()
			tidal.MigrateLegacyToken()

			var keys []tidal.ClientKey
			if tidalClientID != "" {
				keys = []tidal.ClientKey{{ID: tidalClientID, Secret: tidalClientSecret}}
			} else {
				keys = tidal.LoginKeys(ctx)
			}

			da, key, err := tidal.StartDeviceLogin(ctx, keys)
			if err != nil {
				exitWith("%v", err)
			}
			link := da.VerificationURIComplete
			if link == "" {
				link = da.VerificationURI
			}
			if link != "" && !hasScheme(link) {
				link = "https://" + link
			}
			fmt.Printf("\nOpen this link and log in to Tidal:\n\n    %s\n\n", link)
			if da.UserCode != "" {
				fmt.Printf("If asked for a code, enter: %s\n\n", da.UserCode)
			}
			fmt.Println("Waiting for approval...")

			if err := tidal.WaitForDeviceLogin(ctx, da, key); err != nil {
				exitWith("Login failed: %v", err)
			}
			fmt.Printf("Token saved to %s\n", tidal.TokenFilePath())

			if err := tidal.CheckCredentials(ctx); err != nil {
				exitWith("The token was saved but a test request failed: %v", err)
			}
			fmt.Println("Tidal login OK.")
		},
	}

	tidalStatusCmd = &cobra.Command{
		Use:   "status",
		Short: "Check that the saved Tidal token works",
		Run: func(cmd *cobra.Command, args []string) {
			tidal.MigrateLegacyToken()
			fmt.Printf("Token file: %s\n", tidal.TokenFilePath())
			if err := tidal.CheckCredentials(cmd.Context()); err != nil {
				exitWith("Tidal is NOT working: %v", err)
			}
			fmt.Println("Tidal OK.")
		},
	}
)

func hasScheme(s string) bool {
	return len(s) > 8 && (s[:7] == "http://" || s[:8] == "https://")
}

func exitWith(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
