package sandbox

// The sandbox host (`freehand sandbox-host`, a Linux build of the same
// binary) runs inside the distribution and talks to the harness with one JSON
// object per line: requests on its stdin, replies on its stdout.
//
// Harness → host:
//
//	{"op":"probe","id":1,"worktree":"/mnt/a/x","mode":"sandbox"}
//	{"op":"exec","id":2,"run":"<label>","argv":[...],"timeout_ms":5000}
//	{"op":"kill","id":2}
//	{"op":"scan","id":3,"run":"<label>"}
//
// Host → harness:
//
//	{"op":"ready","distro":"Ubuntu","home":"/home/u","pid":42}   once, first
//	{"op":"out","id":2,"data":"<base64>"}                        output chunk
//	{"op":"exit","id":2,"code":0,"killed":false}                 end of exec
//	{"op":"result","id":1,"code":0,"error":"..."}                probe answer
//	{"op":"result","id":3,"pids":[...]}                          scan answer
//
// Closing the host's stdin kills every running command and ends the host.

// Probe result codes.
const (
	probeNoBwrap    = 101
	probeNoWorktree = 102
	probeNoUserns   = 103
)

// HostCommand is the hidden subcommand that runs the sandbox host.
const HostCommand = "sandbox-host"

type message struct {
	Op        string   `json:"op"`
	ID        uint64   `json:"id,omitempty"`
	Run       string   `json:"run,omitempty"`
	Argv      []string `json:"argv,omitempty"`
	TimeoutMS int64    `json:"timeout_ms,omitempty"`
	Worktree  string   `json:"worktree,omitempty"`
	Mode      string   `json:"mode,omitempty"`
	Data      []byte   `json:"data,omitempty"`
	Code      int      `json:"code"`
	Killed    bool     `json:"killed,omitempty"`
	Error     string   `json:"error,omitempty"`
	PIDs      []int    `json:"pids,omitempty"`
	Distro    string   `json:"distro,omitempty"`
	Home      string   `json:"home,omitempty"`
	PID       int      `json:"pid,omitempty"`
}
