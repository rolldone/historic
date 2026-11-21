// Package syncer implements the CLI side of the Historic WebApp connection:
// device-flow login, workspace binding, and the one-way delta sync that feeds
// POST /api/ingest/ops (Kontrak Payload Sync v1, WO 01a).
//
// Everything here is opt-in. A workspace with no credentials in the global
// directory and no `.historic/.sync/binding.json` never reaches the network:
// the hook returns a skipped result and the calling command stays byte
// identical to a build without this package.
package syncer
