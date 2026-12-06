#!/system/bin/sh
# Started by init (grev.rc) in the adbd domain, which may switch itself to su
# (the route adb root uses): init is not allowed to start su directly.
echo -n u:r:su:s0 > /proc/self/attr/current
cd /data/local/grev || exit 1
# Keep one old log of up to 1 MB.
if [ -f grevdots.log ] && [ "$(toybox stat -c %s grevdots.log)" -gt 1000000 ]; then
    mv grevdots.log grevdots.log.1
fi
exec ./grevdots >> grevdots.log 2>&1
