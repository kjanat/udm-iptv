// Package updater selects, downloads, verifies and activates releases.
//
// The CLI supplies progress writers and the configuration and state paths.
// Network setup and daemon supervision stay outside this package. Installation
// state, operation locks and Debian package operations belong to installer.
//
// Standalone updates hold the installation lock through download, then run the
// install step of the new executable, the same step the Debian postinstall runs.
// That step takes the lock, rewrites the service files and rolls the executable
// and those files back when activation or the health check fails. A cancelled
// upgrade sends the step SIGTERM, and the step finishes its rollback before it
// exits. Debian updates delegate to apt without the lock, and postinstall
// acquires it.
//
// This is an internal separation, not a separately deployed updater or a
// candidate-version preflight protocol; release verification remains mandatory.
package updater
