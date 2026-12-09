// Package spool is the durable queue of PRD-09: a pebble-backed per-destination
// message spool with persist-before-return appends, TTL expiry, limits, and a
// receiver-side dedup table.
package spool
