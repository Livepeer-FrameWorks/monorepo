package updater

// mistProcRoot is the process table Helmsman searches for the MistControllers
// it signals, restarts and waits on. Checks of one already known process read
// /proc directly. Tests point it at an empty
// directory, because on a shared machine the real table also lists other
// users' MistControllers running under the same uid.
var mistProcRoot = "/proc"
