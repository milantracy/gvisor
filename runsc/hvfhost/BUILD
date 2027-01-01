load("//pkg/hvf/entitle:defs.bzl", "hvf_signed_binary")
load("//tools:defs.bzl", "go_binary", "go_library")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "hvfhost",
    srcs = [
        "abi_darwin_arm64.go",
        "calls_darwin_arm64.go",
        "confine_darwin_arm64.go",
        "fd_darwin_arm64.go",
        "futex_darwin_arm64.go",
        "hvfhost.go",
        "libc_darwin_arm64.s",
        "libc_darwin_arm64_unsafe.go",
        "main_darwin_arm64.go",
        "mem_darwin_arm64_unsafe.go",
        "mm_darwin_arm64.go",
        "poll_darwin_arm64.go",
        "ram_darwin_arm64.go",
        "signal_darwin_arm64.go",
        "socket_darwin_arm64.go",
        "syscall_darwin_arm64.go",
        "thread_darwin_arm64.go",
        "tty_darwin_arm64.go",
    ],
    visibility = ["//runsc/hvfhost:__subpackages__"],
    deps = [
        "//pkg/hvf",
        "//pkg/seatbelt",
        "//pkg/sync",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_binary(
    name = "gvisor_hvf_host_unsigned",
    srcs = ["cmd/main.go"],
    pure = True,
    tags = ["manual"],
    target_compatible_with = [
        "@platforms//os:macos",
        "@platforms//cpu:aarch64",
    ],
    deps = [":hvfhost"],
)

# gvisor_hvf_host is ad-hoc signed with the hypervisor entitlement, which
# needs no developer account.
hvf_signed_binary(
    name = "gvisor_hvf_host",
    binary = ":gvisor_hvf_host_unsigned",
    tags = [
        "local",
        "manual",
    ],
    target_compatible_with = [
        "@platforms//os:macos",
        "@platforms//cpu:aarch64",
    ],
    visibility = ["//visibility:public"],
)
