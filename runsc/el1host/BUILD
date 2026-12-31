load("//pkg/hvf/entitle:defs.bzl", "hvf_signed_binary")
load("//tools:defs.bzl", "cc_binary")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

cc_binary(
    name = "el1host",
    srcs = ["el1host.c"],
    copts = [
        "-O2",
        "-std=c11",
        "-Wall",
        "-Wextra",
        "-Werror",
        # The program needs macOS 14.4 (os_sync_wait_on_address), which is
        # later than the deployment target of the toolchain.
        "-Wno-unguarded-availability-new",
    ],
    linkopts = [
        "-framework",
        "Hypervisor",
    ],
    target_compatible_with = [
        "@platforms//os:macos",
        "@platforms//cpu:aarch64",
    ],
)

# gvisor_el1_host is el1host, ad-hoc signed with the hypervisor entitlement.
hvf_signed_binary(
    name = "gvisor_el1_host",
    binary = ":el1host",
    target_compatible_with = [
        "@platforms//os:macos",
        "@platforms//cpu:aarch64",
    ],
    visibility = ["//visibility:public"],
)
