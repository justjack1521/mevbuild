# Reads built AssetBundles and reports every Material whose shader link is empty.
#
# Unity's build writes a material's shader as an empty link (no warning) when the
# build's cached dependency data leaves the shader out; on device that material
# draws pink, again without an error. See bundlecheck.go.
#
# Usage: python -I check.py <file listing one bundle path per line>
# Output: one JSON object per line -
#   {"broken": {"bundle": ..., "material": ...}}
#   {"unreadable": {"bundle": ..., "error": ...}}
#   {"done": {"bundles": N, "materials": M}}    (always last)
import json
import os
import sys

try:
    import UnityPy
except ImportError:
    print(json.dumps({"fatal": "UnityPy is not installed for this Python (pip install UnityPy)"}))
    sys.exit(3)


def emit(**kw):
    print(json.dumps(kw), flush=True)


def main():
    with open(sys.argv[1], encoding="utf-8") as f:
        paths = [line.strip() for line in f if line.strip()]
    bundles = materials = 0
    for path in paths:
        name = os.path.basename(path)
        if not os.path.isfile(path):
            # UnityPy.load takes a missing path without complaint and finds nothing.
            emit(unreadable={"bundle": name, "error": "file not found"})
            continue
        try:
            env = UnityPy.load(path)
            if not env.objects:
                emit(unreadable={"bundle": name, "error": "no objects (not an AssetBundle?)"})
                continue
            for obj in env.objects:
                if obj.type.name != "Material":
                    continue
                tree = obj.read_typetree()
                materials += 1
                if tree["m_Shader"]["m_PathID"] == 0:
                    emit(broken={"bundle": name, "material": tree.get("m_Name", "?")})
            bundles += 1
        except Exception as e:  # one bad bundle should not hide the rest
            emit(unreadable={"bundle": name, "error": "%s: %s" % (type(e).__name__, e)})
    emit(done={"bundles": bundles, "materials": materials})


main()
