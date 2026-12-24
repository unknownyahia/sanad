// Package base holds the Kubernetes files that a program of the platform applies.
package base

import _ "embed"

// Tenant is everything that one tenant needs in the cluster, with TENANT in place of its name
// and REPOSITORY in place of the one that its specs come from.
//
//go:embed tenant.yaml
var Tenant string
