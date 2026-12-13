// Package buildq implements the global Guild Hall build queue (Master Plan 5.4, 7.4, 12.1, 12.8,
// Part 20 C12, Part 21; Dev Plan §4.2–§4.3, §4.7–§4.8, §4.10–§4.11, §19.6–§19.7; rules R1, R6, R7,
// R9, R13, R14, R16, R17, R25, R27, R42, R48, R56).
//
// WP-022 established the single-slot hub queue, SQLite persistence, Unix domain socket server at
// $GH/run/buildd.sock, turn-token authenticated shim endpoints, and Connect BuildService handlers.
// WP-112 completes the build queue with all job kinds, resource classes and heavy job types
// (including 8 GB lean `node_required` rules), priority/fairness/coalescing ordering, V6 median
// ETA estimation, multi-slot global routing across hub, remote build nodes, cloud runners, and
// the exclusive heavy-job window, release sign-off (`Held`), operational guards (pause, kill
// switch, disk >= 85%, memory guard, UPS battery), and full stream event emission.
package buildq
