
package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

# gvisor_hvf_host is built with the C compiler and the SDK of the host,
# because it needs Hypervisor.framework. It is ad-hoc signed with the
# hypervisor entitlement, which needs no developer account.
genrule(
    name = "gvisor_hvf_host",
    srcs = [
        "hvfhost.c",
        "hypervisor.entitlements",
    ],
    outs = ["gvisor_hvf_host_signed/gvisor_hvf_host"],
    cmd = "/usr/bin/clang -arch arm64 -O2 -std=c11 -Wall -Wextra -Werror " +
          # The program needs macOS 14.4 (os_sync_wait_on_address).
          "-mmacosx-version-min=14.4 " +
          "-o $@ $(location hvfhost.c) -framework Hypervisor && " +
          "/usr/bin/codesign -f -s - --entitlements " +
          "$(location hypervisor.entitlements) $@",
    executable = True,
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
