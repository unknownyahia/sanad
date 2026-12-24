// Command sshwords prints the ssh command that a process of the platform uses with a key of its
// own, for the tests of the recovery store. So a test asks the store in exactly the same way.
//
//	sshwords LOGIN
//	sshwords -install USER@HOST:FOLDER -door records|backups LOGIN
//
// The second form gives the login access first, as `make platform` does it.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"

	"sanad.internal/internal/remote"
)

func main() {
	store, door := flag.String("install", "", "the store"), flag.String("door", "records", "records or backups")
	flag.Parse()
	login := remote.Login(flag.Arg(0))
	if *store != "" {
		folder, err := remote.Parse(*store)
		if err != nil {
			log.Fatal(err)
		}
		folder.Door = map[string]remote.Door{"records": remote.Records, "backups": remote.Backups}[*door]
		if _, err := login.Install(context.Background(), folder); err != nil {
			log.Fatal(err)
		}
	}
	json.NewEncoder(os.Stdout).Encode(login.SSH())
}
