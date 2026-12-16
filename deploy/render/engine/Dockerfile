# The LyEve engine image as published, run as root. The engine writes its
# signing key to the persistent disk at /var/lib/lyeve and refuses to start
# when it cannot, and a disk mounted owned by root is not writable by the
# image's own user.
FROM ghcr.io/lyeve-labs/lyeve-core:0.66.0
USER 0:0
