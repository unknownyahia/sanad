// Package contracts holds the API's contract, so that the API itself can compare every
// request with it.
package contracts

import _ "embed"

//go:embed openapi.yaml
var OpenAPI []byte

// ForgeRule is the protection of main in every tenant's repository, with MAINTAINERS in
// place of the accounts whose approval counts.
//
//go:embed forge-rule.json
var ForgeRule []byte
