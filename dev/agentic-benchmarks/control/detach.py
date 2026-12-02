"""detach.py LOG_FILE COMMAND [ARG...]: starts COMMAND in a new session, detached from this terminal and from
the program that started it, with stdout and stderr appended to LOG_FILE and stdin from /dev/null. The
command keeps running when the starting shell, SSH connection or agent session ends (macOS has no setsid
command; on Linux "setsid nohup" does the same)."""
import os
import sys

if os.fork():
    sys.exit(0)
os.setsid()
log = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o644)
os.dup2(log, 1)
os.dup2(log, 2)
os.dup2(os.open(os.devnull, os.O_RDONLY), 0)
os.execvp(sys.argv[2], sys.argv[2:])
