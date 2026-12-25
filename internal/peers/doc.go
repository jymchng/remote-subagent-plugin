// Package peers maintains the per-entity unix "peer sockets" of PRD-03.
//
// For every entity in a registry.Registry a socket named
// <entity.ID.FileSafe()>.sock is kept under Config.Dir, together with alias
// symlinks (@<alias>.sock) and the reserved well-known sockets (@rsap.sock,
// @all.sock, @machine:<name>.sock, @group:<name>.sock), and for each of these a
// name without "@" that Claude Code's SendMessage takes (see Handler). Every NDJSON line written to such a socket
// is passed to a Handler together with a destination string.
package peers
