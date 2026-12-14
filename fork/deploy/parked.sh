#!/bin/sh
# Stand-in for the legacy proxy during migrate.sh's cutover. The legacy launchd job has KeepAlive=true,
# so launchd respawns its program as soon as the drained proxy exits; migrate.sh points the job's
# program link here first, so the respawn only sleeps until migrate.sh boots the job out.
exec /bin/sleep 86400
