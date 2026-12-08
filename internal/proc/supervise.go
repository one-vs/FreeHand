package proc

// GroupCommand is the first argument that makes the freehand binary a group
// supervisor (see Supervise).
const GroupCommand = "__group"

// Supervisor, when set, is the program (the running freehand binary) that
// leads each command's process group on POSIX systems: it runs the command and
// kills the whole group if the harness dies without doing so (Windows needs no
// such leader: the Job Object dies with the harness). Empty: commands lead
// their own group.
var Supervisor string
