// Command tenant-setup gives a tenant everything it needs: the repository with the rule on
// main, the accounts, the roles, the copy in the recovery store, and the objects in the
// cluster. Later it brings a changed description into force, for example with another
// maintainer. The operator runs it.
//
//	tenant-setup [flags] FILE
//	tenant-setup [flags] -administrators vera
//
// The second form says who may use the routes under /v1/admin. It says what it changes. Running
// it again with the same words changes nothing.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/onboarding"
)

func main() {
	var (
		forgeAt    = flag.String("forge", "", "address of the forge")
		inCluster  = flag.String("forge-in-cluster", "", "address of the forge for Argo CD, if it is another one")
		admin      = flag.String("forge-admin", "platform-operator", "site administrator of the forge")
		adminToken = flag.String("forge-token-file", "", "file with the administrator's token")
		adminPass  = flag.String("forge-password-file", "", "file with the administrator's password")
		passwords  = flag.String("forge-passwords", "", "folder for the first password of each new account in the forge")
		keycloak   = flag.String("keycloak", "", "address of Keycloak")
		realm      = flag.String("realm", "sanad", "Keycloak's realm that signs people in")
		keyPass    = flag.String("keycloak-password-file", "", "file with the password of Keycloak's administrator")
		database   = flag.String("database", "", "the journal's database with the operator's login, without the password")
		dataPass   = flag.String("database-password-file", "", "file with that password")
		mirrors    = flag.String("mirrors", "", "folder on the recovery store for the copies of the repositories")
		kubectl    = flag.String("context", "", "context of kubectl")
		admins     = flag.String("administrators", "", "make exactly these people administrators of the platform, instead of setting up a tenant")
	)
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if (flag.NArg() == 1) == (*admins != "") {
		flag.Usage()
		os.Exit(2)
	}
	err := func() error {
		var tenant onboarding.Description
		if *admins == "" {
			text, err := os.ReadFile(flag.Arg(0))
			if err != nil {
				return err
			}
			if tenant, err = onboarding.Read(text); err != nil {
				return fmt.Errorf("%s: %w", flag.Arg(0), err)
			}
		}
		secrets := map[string]string{}
		for name, file := range map[string]string{"token": *adminToken, "password": *adminPass} {
			text, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			secrets[name] = strings.TrimSpace(string(text))
		}
		peoples, err := onboarding.KeycloakPassword(*keyPass)
		if err != nil {
			return err
		}
		book, err := journal.Open(ctx, *database, *dataPass, "operator")
		if err != nil {
			return err
		}
		defer book.Close()
		password := forge.New(*forgeAt, "", time.Minute)
		password.User, password.Password = *admin, secrets["password"]
		if *inCluster == "" {
			inCluster = forgeAt
		}
		changes := 0
		setup := onboarding.Setup{
			Forge: forge.New(*forgeAt, secrets["token"], time.Minute), Admin: password, InCluster: strings.TrimSuffix(*inCluster, "/"),
			Password: func(account string) (string, error) { return journal.Secret(filepath.Join(*passwords, account)) },
			Journal:  book, Mirrors: *mirrors, Cluster: onboarding.Cluster{Context: *kubectl},
			Issuer:  *keycloak + "/realms/" + *realm,
			Subject: onboarding.Keycloak{Address: *keycloak, Realm: *realm, Password: peoples, HTTP: &http.Client{Timeout: 30 * time.Second}}.Subject,
			Say:     func(format string, args ...any) { changes++; fmt.Printf(format+"\n", args...) },
		}
		what := tenant.Name
		if *admins != "" {
			what = "administrators"
			err = setup.Administrators(ctx, strings.FieldsFunc(*admins, func(r rune) bool { return r == ',' || r == ' ' }))
		} else {
			err = forge.Patiently(ctx, time.Minute, func() {
				fmt.Fprintln(os.Stderr, "the forge does not answer. This waits for it, for up to a minute")
			}, func() error { return setup.Apply(ctx, tenant) })
		}
		if err == nil && changes == 0 {
			fmt.Printf("%s: nothing to change\n", what)
		}
		return err
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
