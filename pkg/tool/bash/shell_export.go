package bash

// ShellCommand is the shell the Bash tool runs commands with, exported so a
// plugin's host.spawn({cmd: "bash"}) means that same shell: the per-user
// Windows install keeps its bundled bash off PATH, where a bare lookup finds
// nothing.
func ShellCommand() string {
	return resolveShellCommand()
}
