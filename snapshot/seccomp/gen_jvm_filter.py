#!/usr/bin/env python3
"""Generate the BPF filter the snapshot builder applies to the game JVM (amd64) from Docker's default seccomp profile.

    gen_jvm_filter.py default.json jvm-seccomp-amd64.bpf

The filter is Docker's default profile *as it applies to a container process without capabilities*: every rule that Docker only enables
for a capability (ptrace, kcmp, mount namespaces via clone, settimeofday, ...) is left out, argument-restricted rules are kept, anything
else returns EPERM. The builder container itself runs without a seccomp profile because CRIU's dump needs a tracer that is not
seccomp-filtered (PTRACE_O_SUSPEND_SECCOMP); only the JVM, which is what runs plugin code, is filtered, and CRIU carries the filter into the image.
Needs python3-seccomp (libseccomp). Source of default.json: https://github.com/moby/profiles (seccomp/default.json).
"""
import json, sys
import seccomp

OPS = {"SCMP_CMP_EQ": seccomp.EQ, "SCMP_CMP_NE": seccomp.NE, "SCMP_CMP_LT": seccomp.LT, "SCMP_CMP_LE": seccomp.LE,
       "SCMP_CMP_GT": seccomp.GT, "SCMP_CMP_GE": seccomp.GE}
prof = json.load(open(sys.argv[1]))
f = seccomp.SyscallFilter(defaction=seccomp.ERRNO(1))
for r in prof["syscalls"]:
    inc, exc = r.get("includes", {}), r.get("excludes", {})
    if inc.get("caps"):
        continue                       # needs a capability the JVM does not have
    if inc.get("arches") and "amd64" not in inc["arches"]:
        continue
    if "amd64" in exc.get("arches", []):
        continue
    act = r["action"]
    if act == "SCMP_ACT_ALLOW":
        action = seccomp.ALLOW
    elif act == "SCMP_ACT_ERRNO":
        action = seccomp.ERRNO(r.get("errnoRet", 1))
    else:
        continue
    for name in r["names"]:
        try:
            if r.get("args"):
                cmps = []
                for a in r["args"]:
                    if a["op"] == "SCMP_CMP_MASKED_EQ":
                        # Docker: (arg & value) == valueTwo (valueTwo defaults to 0)
                        cmps.append(seccomp.Arg(a["index"], seccomp.MASKED_EQ, a["value"], a.get("valueTwo", 0)))
                    else:
                        cmps.append(seccomp.Arg(a["index"], OPS[a["op"]], a["value"]))
                f.add_rule(action, name, *cmps)
            else:
                f.add_rule(action, name)
        except Exception as e:          # syscall unknown to this libseccomp/arch
            print("skip", name, e, file=sys.stderr)
with open(sys.argv[2], "wb") as out:
    f.export_bpf(out)
