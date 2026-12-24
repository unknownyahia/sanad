// Command platform-setup prepares the stores of one environment. The operator runs it before
// the platform's processes start for the first time, and after every upgrade. Running it
// again changes nothing that is already there.
//
// It runs the missing migrations of the journal, and gives every process its own login. With
// a ledger and a forge, it also creates the recovery ledger, ties the journal to it, and gives
// the processes their accounts in the forge. If the ledger is on another computer, the merge
// service gets a key of its own for it. Only for this, the operator's own key is needed. The
// portal gets its place at the identity provider.
//
// If one of the stores came back from a copy, it closes the journal, and only a recovery opens it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/onboarding"
	"sanad.internal/internal/remote"
)

func main() {
	var (
		database    = flag.String("database", "", "the journal's database as its owner, without the password")
		passFile    = flag.String("database-password-file", "", "file with the owner's password")
		logins      = flag.String("logins", "", "folder with one password file for each process. Missing files are created.")
		recovery    = flag.String("ledger", "", "address of the recovery ledger. It is created if it is missing.")
		login       = flag.String("recovery-login", "", "folder for the merge service's key to a ledger on another computer. It is created if it is missing.")
		environment = flag.String("environment", "lab", "name of this environment, which its ledger carries")
		forgeAt     = flag.String("forge", "", "address of the forge")
		admin       = flag.String("forge-admin", "platform-operator", "site administrator of the forge")
		adminToken  = flag.String("forge-token-file", "", "file with the administrator's token")
		adminPass   = flag.String("forge-password-file", "", "file with the administrator's password")
		tokens      = flag.String("forge-tokens", "", "folder for the tokens of the processes. Missing files are created.")
		forgeCopy   = flag.String("forge-copy", "", "file that a restore of the forge has left, and that a recovery takes away")
		portal      = flag.String("portal", "", "address of the portal as a browser reaches it")
		portalPass  = flag.String("portal-secret-file", "", "file with the portal's password at Keycloak. It is created if it is missing.")
		keycloak    = flag.String("keycloak", "", "address of Keycloak")
		realm       = flag.String("realm", "sanad", "Keycloak's realm that signs people in")
		keyPass     = flag.String("keycloak-password-file", "", "file with the password of Keycloak's administrator")
	)
	flag.Parse()
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	db, err := connect(ctx, *database, *passFile)
	if err == nil {
		defer db.Close(ctx)
		err = prepareJournal(ctx, db, *logins)
	}
	if err == nil && *recovery != "" {
		err = prepareLedger(ctx, db, *recovery, *environment, *forgeCopy)
	}
	if err == nil && *recovery != "" && *login != "" {
		err = prepareLogin(ctx, *recovery, remote.Login(*login))
	}
	if err == nil && *forgeAt != "" {
		err = prepareForge(ctx, *forgeAt, *admin, *adminToken, *adminPass, *tokens)
	}
	if err == nil && *portal != "" {
		err = preparePortal(ctx, *keycloak, *realm, *keyPass, *portal, *portalPass)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func connect(ctx context.Context, address, passFile string) (*pgx.Conn, error) {
	config, err := pgx.ParseConfig(address)
	if err != nil {
		return nil, err
	}
	password, err := secret(passFile)
	if err != nil {
		return nil, err
	}
	config.Password = password
	return pgx.ConnectConfig(ctx, config)
}

func secret(file string) (string, error) {
	text, err := os.ReadFile(file)
	return strings.TrimSpace(string(text)), err
}

func prepareJournal(ctx context.Context, db *pgx.Conn, logins string) error {
	done, err := journal.Migrate(ctx, db)
	for _, name := range done {
		fmt.Println("journal: ran", name)
	}
	if err != nil {
		return fmt.Errorf("the journal: %w", err)
	}
	if len(done) == 0 {
		fmt.Println("journal: every migration is there")
	}
	if err := journal.SetLogins(ctx, db, logins); err != nil {
		return fmt.Errorf("the journal: %w", err)
	}
	fmt.Println("journal: every process has its login")
	return nil
}

// prepareLedger ties a new journal to the ledger. If the ledger has records already, then the
// journal has lost them, and nothing may be written before the recovery has brought them back.
func prepareLedger(ctx context.Context, db *pgx.Conn, address, environment, forgeCopy string) error {
	if err := ledger.Create(ctx, address, environment); err == nil {
		fmt.Println("ledger: created it for the environment", environment)
	} else if !errors.Is(err, ledger.ErrExists) {
		return fmt.Errorf("the ledger: %w", err)
	}
	work, err := os.MkdirTemp("", "sanad-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	book, err := ledger.Open(ctx, work+"/ledger.git", address, environment)
	if err != nil {
		return fmt.Errorf("the ledger: %w", err)
	}
	epoch, err := book.Epoch(ctx)
	if err != nil {
		return err
	}
	head, err := book.Head(ctx)
	if err != nil {
		return err
	}
	unused, err := book.Unused(ctx)
	if err != nil {
		return err
	}
	mode, why := "open", "a new environment"
	if !unused {
		mode, why = "recovery", "the ledger knows more than this journal"
	}
	created, err := journal.Begin(ctx, db, epoch, head, mode, why)
	if err != nil {
		return err
	}
	if created {
		fmt.Printf("journal: it belongs to the recovery epoch %s, and its write mode is %s\n", epoch, mode)
	} else {
		fmt.Println("journal: it is tied to a ledger already")
	}
	_, err = os.Stat(forgeCopy)
	if _, err = journal.Distrust(ctx, db, epoch, err == nil); err != nil {
		return err
	}
	if why, closed, err := journal.Closed(ctx, db); err != nil {
		return err
	} else if closed {
		fmt.Printf("journal: nobody can write, because %s. make recover says what to do\n", why)
	}
	return nil
}

// prepareLogin lets the merge service reach the folder with the ledger, and nothing else on that
// computer. A ledger on this one needs no key.
func prepareLogin(ctx context.Context, address string, login remote.Login) error {
	store, err := remote.Parse(address)
	if err != nil || store.Host == "" {
		return err
	}
	store.Path = path.Dir(store.Path)
	changed, err := login.Install(ctx, store)
	if err != nil {
		return fmt.Errorf("the key for the recovery store: %w", err)
	}
	for line := range strings.Lines(changed) {
		fmt.Println("recovery store: wrote", strings.TrimSpace(line))
	}
	store.Path, store.Login = store.Path+"/images", login
	if _, err := store.Ask(ctx, nil, "image-list"); err != nil {
		return fmt.Errorf("the new key does not work: %w", err)
	}
	fmt.Println("recovery store: the merge service has a key of its own")
	return nil
}

func prepareForge(ctx context.Context, address, admin, tokenFile, passFile, folder string) error {
	token, err := secret(tokenFile)
	if err != nil {
		return err
	}
	password, err := secret(passFile)
	if err != nil {
		return err
	}
	operator := forge.New(address, "", time.Minute)
	operator.User, operator.Password = admin, password
	setup := onboarding.Setup{Forge: forge.New(address, token, time.Minute), Admin: operator,
		Password: func(account string) (string, error) { return journal.Secret(folder + "/" + account) },
		Say:      func(format string, args ...any) { fmt.Printf(format+"\n", args...) }}
	if err := setup.Accounts(ctx, folder); err != nil {
		return fmt.Errorf("the forge: %w", err)
	}
	fmt.Println("forge: every process has its account")
	return nil
}

// preparePortal lets the portal sign people in. Neither the apps nor the operator need the portal,
// so the other processes also start while Keycloak is away.
func preparePortal(ctx context.Context, keycloak, realm, passFile, address, secretFile string) error {
	admin, err := onboarding.KeycloakPassword(passFile)
	if err != nil {
		return err
	}
	password, err := journal.Secret(secretFile)
	if err != nil {
		return err
	}
	at := onboarding.Keycloak{Address: keycloak, Realm: realm, Password: admin, HTTP: &http.Client{Timeout: 30 * time.Second}}
	changed, err := at.Portal(ctx, address, password)
	switch {
	case errors.Is(err, onboarding.ErrAway):
		fmt.Println("sign-in: Keycloak does not answer, so nobody can use the portal. Run make platform again when it is back")
		return nil
	case err != nil:
		return fmt.Errorf("the sign-in of the portal: %w", err)
	case changed:
		fmt.Println("sign-in: the portal at", address, "can sign people in")
	default:
		fmt.Println("sign-in: Keycloak knows the portal already")
	}
	return nil
}
