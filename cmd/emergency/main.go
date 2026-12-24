// Command emergency is the operator's way past the merge service (docs/internals.md, Emergency
// change). The platform has to be paused before. docs/runbooks/emergency-change.md says when to use it.
//
//	emergency [flags] -person mona -minutes 30 -reason "..." TENANT
//	emergency [flags] -end TENANT
//	emergency [flags] -end-expired
//	emergency [flags] -put-back TENANT
//
// The first form lets one person push to main of the tenant. It stays until the time is over or
// somebody presses Enter, and then takes the right back. If it was killed before that, the second
// form does the rest. The third one does it for every tenant in which the time is over. The last
// one ends such an access as well, and gives main the content of the platform's last merge again.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"sanad.internal/internal/emergency"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
)

func main() {
	var (
		forgeAt   = flag.String("forge", "", "address of the forge")
		admin     = flag.String("forge-admin", "platform-operator", "site administrator of the forge")
		tokenFile = flag.String("forge-token-file", "", "file with the administrator's token")
		database  = flag.String("database", "", "the journal's database with the operator's login, without the password")
		dataPass  = flag.String("database-password-file", "", "file with that password")
		person    = flag.String("person", "", "the forge account that may push")
		minutes   = flag.Int("minutes", 30, "how long, at most 240")
		reason    = flag.String("reason", "", "why this cannot wait for the merge service")
		end       = flag.Bool("end", false, "take the right back from whoever has it")
		expired   = flag.Bool("end-expired", false, "do that for every tenant in which the time is over")
		putBack   = flag.Bool("put-back", false, "give main the content of the last merge again")
	)
	flag.Parse()
	// The hang-up comes when somebody closes the terminal.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	forms := 0
	for _, asked := range []bool{*person != "", *end, *expired, *putBack} {
		if asked {
			forms++
		}
	}
	tenant := flag.Arg(0)
	if forms != 1 || (tenant == "") != *expired || flag.NArg() > 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := func() error {
		token, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		book, err := journal.Open(ctx, *database, *dataPass, "operator")
		if err != nil {
			return err
		}
		defer book.Close()
		desk := emergency.Desk{Forge: forge.New(*forgeAt, strings.TrimSpace(string(token)), time.Minute), Account: *admin, Journal: book,
			Say: func(format string, args ...any) { fmt.Printf(format+"\n", args...) }}
		switch {
		case *end:
			return finish(ctx, desk, tenant)
		case *expired:
			ended, err := desk.EndExpired(ctx)
			for _, tenant := range ended {
				fmt.Printf("The emergency access to %s had expired, and is taken back now.\n", tenant)
			}
			return err
		case *putBack:
			commit, err := desk.PutBack(ctx, tenant)
			if err != nil {
				return err
			}
			if commit == "" {
				fmt.Printf("main of %s holds the content of the last merge already.\n", tenant)
			} else {
				fmt.Printf("main of %s holds the content of the last merge again, in commit %s.\n", tenant, commit)
			}
			fmt.Println("The merge service notices that within seconds. Then open the platform with sanad admin open.")
			return nil
		}
		if strings.TrimSpace(*reason) == "" {
			return errors.New("the option -reason is missing")
		}
		repository, until, err := desk.Give(ctx, tenant, *person, *reason, time.Duration(*minutes)*time.Minute)
		if err != nil {
			return err
		}
		fmt.Printf("%s can push to main of %s until %s:\n\n  git clone %s\n\nLeave this window open, and press Enter when the change is there.\n",
			*person, tenant, until.Format("15:04:05"), strings.Replace(*forgeAt, "://", "://"+*person+"@", 1)+"/"+repository+".git")
		wait(ctx, until)
		return finish(context.WithoutCancel(ctx), desk, tenant)
	}(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func finish(ctx context.Context, desk emergency.Desk, tenant string) error {
	ended, err := desk.End(ctx, tenant)
	if err != nil {
		return fmt.Errorf("the right is not taken back completely, so repeat this with -end: %w", err)
	}
	if ended {
		fmt.Printf("Nobody has emergency access to %s any more.\n", tenant)
	} else {
		fmt.Printf("Nobody had emergency access to %s.\n", tenant)
	}
	return nil
}

// wait returns when the time is over, somebody has pressed Enter, or the program is asked to end.
// It looks at the clock on the wall, because the other one stands still while a laptop sleeps.
func wait(ctx context.Context, until time.Time) {
	enter := make(chan struct{})
	go func() {
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err == nil { // without a terminal there is no Enter
			close(enter)
		}
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for time.Now().Round(0).Before(until.Round(0)) {
		select {
		case <-tick.C:
		case <-enter:
			return
		case <-ctx.Done():
			return
		}
	}
}
