# Description:
#   This VDSO is a shared library that provides the same interfaces as the
#   normal system VDSO (time, gettimeofday, clock_gettimeofday) but which uses
#   timekeeping parameters managed by the sandbox kernel.

load("@bazel_skylib//lib:selects.bzl", "selects")
load("@bazel_skylib//rules:common_settings.bzl", "bool_flag")
load("@rules_python//python:py_test.bzl", "py_test")
load("//tools:arch.bzl", "select_arch")
load("//tools:defs.bzl", "cc_binary", "cc_readelf")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

exports_files(["check_vdso.py"])

filegroup(
    name = "linker_script",
    srcs = select_arch(
        amd64 = ["vdso_amd64.lds"],
        arm64 = ["vdso_arm64.lds"],
        no_match_error = "unsupported architecture",
    ),
)

cc_binary(
    name = "vdso.so",
    srcs = [
        "barrier.h",
        "compiler.h",
        "cycle_clock.h",
        "seqlock.h",
        "syscalls.h",
        "vdso.cc",
        "vdso_time.cc",
        "vdso_time.h",
    ],
    additional_linker_inputs = [":linker_script"],
    copts = [
        "-O2",
        "-std=c++11",
        "-fPIC",
        "-fno-sanitize=all",
        # Some toolchains enable stack protector by default. Disable it, the
        # VDSO has no hooks to handle failures.
        "-fno-stack-protector",
    ],
    features = [
        # CFI requires ThinLTO, which is disabled below.
        "-cfi",
        "-coverage",
        "-default_link_flags",
        "-pie",
        # The vDSO is freestanding. Under ThinLTO, the C++ runtime's bitcode
        # objects are added to the link and pull in libc symbols (stderr,
        # free, abort, etc.) that -nostdlib leaves undefined.
        "-thin_lto",
    ],
    link_extra_lib = None,
    linkopts = [
        "-nostdlib",
        "-Wl,-soname=linux-vdso.so.1",
        "-Wl,--hash-style=sysv",
        "-Wl,--no-undefined",
        "-Wl,-Bsymbolic",
        "-Wl,-z,max-page-size=4096",
        "-Wl,-z,common-page-size=4096",
        "-Wl,-T,$(execpath :linker_script)",
    ],
    linkshared = True,
    linkstatic = True,
    stamp = 0,
    visibility = ["//:sandbox"],
)

# Set on macOS hosts by .bazelrc. The host has no Linux C++ toolchain, so the
# vDSO is built with clang and lld against @linux_sysroot.
bool_flag(
    name = "darwin_host",
    build_setting_default = False,
)

config_setting(
    name = "darwin_host_enabled",
    flag_values = {":darwin_host": "True"},
)

selects.config_setting_group(
    name = "darwin_host_amd64",
    match_all = [
        ":darwin_host_enabled",
        "//tools/bazeldefs:amd64",
    ],
)

selects.config_setting_group(
    name = "darwin_host_arm64",
    match_all = [
        ":darwin_host_enabled",
        "//tools/bazeldefs:arm64",
    ],
)

_DARWIN_CC = (
    "LLD=$$(PATH=$$PATH:/opt/homebrew/bin:/usr/local/bin command -v ld.lld) || " +
    "{ echo 'ld.lld not found; run: brew install lld' >&2; exit 1; }; " +
    "clang --ld-path=$$LLD " +
    "--sysroot=$$(dirname $(execpath @linux_sysroot//:sysroot/root)) "
)

# The vDSO for macOS hosts: Apple clang, lld from Homebrew, and Linux headers
# from @linux_sysroot. The options are those of :vdso.so.
genrule(
    name = "vdso_darwin_host",
    srcs = [
        "barrier.h",
        "compiler.h",
        "cycle_clock.h",
        "seqlock.h",
        "syscalls.h",
        "vdso.cc",
        "vdso_amd64.lds",
        "vdso_arm64.lds",
        "vdso_time.cc",
        "vdso_time.h",
        "@linux_sysroot//:sysroot",
        "@linux_sysroot//:sysroot/root",
    ],
    outs = ["vdso_darwin_host.so"],
    cmd = select({
              ":darwin_host_amd64": _DARWIN_CC + "--target=x86_64-linux-gnu ",
              ":darwin_host_arm64": _DARWIN_CC + "--target=aarch64-linux-gnu ",
          }) +
          "-I. " +
          "-O2 " +
          "-std=c++11 " +
          "-fPIC " +
          "-fno-sanitize=all " +
          "-fno-stack-protector " +
          "-shared " +
          "-nostdlib " +
          "-Wl,-soname=linux-vdso.so.1 " +
          "-Wl,--hash-style=sysv " +
          "-Wl,--no-undefined " +
          "-Wl,-Bsymbolic " +
          "-Wl,-z,max-page-size=4096 " +
          "-Wl,-z,common-page-size=4096 " +
          select_arch(
              amd64 = "-Wl,-T$(execpath vdso_amd64.lds) ",
              arm64 = "-Wl,-T$(execpath vdso_arm64.lds) ",
              no_match_error = "unsupported architecture",
          ) +
          "-o $@ " +
          "$(execpath vdso.cc) " +
          "$(execpath vdso_time.cc)",
    tags = ["manual"],
    target_compatible_with = select({
        ":darwin_host_enabled": [],
        "//conditions:default": ["@platforms//:incompatible"],
    }),
)

alias(
    name = "vdso",
    actual = select({
        ":darwin_host_enabled": ":vdso_darwin_host",
        "//conditions:default": ":vdso.so",
    }),
    visibility = ["//:sandbox"],
)

py_test(
    name = "vdso_test",
    srcs = ["check_vdso.py"],
    args = [
        "--check-data",
        "--readelf=$(rootpath {})".format(cc_readelf),
        "--vdso=$(rootpath :vdso)",
    ],
    data = [
        ":vdso",
        cc_readelf,
    ],
    main = "check_vdso.py",
)
