// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cliclient provides the shared HTTP client, identity resolution,
// project inference, flag reordering, exit-code contract, and output
// formatting used across kaos-control CLI subcommands.
package cliclient

// Exit codes (FR-18).
const (
	ExitOK                 = 0
	ExitOpFailed           = 1
	ExitUsage              = 2
	ExitIdentityUnresolved = 3
	ExitForbidden          = 4
)
