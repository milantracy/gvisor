load("//tools:defs.bzl", "go_binary")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

# hvffuzz runs in the virtual machine of gvisor_hvf_host, in the place of the
# Sentry. Build it with
# --platforms=@io_bazel_rules_go//go/toolchain:linux_arm64.
go_binary(
    name = "hvffuzz",
    testonly = True,
    srcs = ["hvffuzz.go"],
    noasan = True,
    pure = True,
    static = True,
    target_compatible_with = [
        "@platforms//os:linux",
        "@platforms//cpu:aarch64",
    ],
)
