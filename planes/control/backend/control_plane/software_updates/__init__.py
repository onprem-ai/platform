"""The software update surface: the release pin's validation, request, and notices.

The distribution service (the license server's download service) is the one
source of truth for what a release is: an offered version is validated against
the release manifest before it is pinned, so the control plane never pins a
release that does not exist or whose manifest digest does not match what the
service serves. PostgreSQL holds the pin (the desired row); the node's updater
resolves it, and the phases it reports ride software-update notices from the
node's management stream through this package's ingester and bus to every
control-plane backend instance's Socket.IO subscribers -- the console log
chunk arc's delivery shape: the notice itself is the notification, one
delivery path per instance, no local-and-distributed pair that can disagree.
"""
