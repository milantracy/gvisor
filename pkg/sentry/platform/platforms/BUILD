# The go_library rule is imported as a different name in this case,
# in order to avoid automated tooling doing the wrong thing with the
# operating-specific dependencies listed below.
load("//tools:defs.bzl", "go_test", "platforms", "select_arch", exempt_go_library = "go_library")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

# el1_only selects a Sentry with the el1 platform only: the Sentry that runs
# in a virtual machine on macOS. Binaries set it with the gvisor_el1 Go tag.
config_setting(
    name = "el1_only",
    flag_values = {"@io_bazel_rules_go//go/config:tags": "gvisor_el1"},
)

exempt_go_library(
    name = "platforms",
    srcs = [
        "platforms.go",
        "platforms_amd64.go",
        "platforms_darwin.go",
        "platforms_el1.go",
    ],
    # Nothing needs to be stateified, and stateify has trouble when select is
    # used to choose deps.
    stateify = False,
    visibility = [
        "//:sandbox",
    ],
    deps = select({
        ":el1_only": ["//pkg/sentry/platform/el1"],
        "@bazel_tools//src/conditions:darwin": ["//pkg/sentry/platform/hvf"],
        "//conditions:default": [
            "//pkg/sentry/platform/%s" % platform
            for platform in platforms
            if "internal" not in platforms[platform] and platform != "slimvm"
        ],
    }) + select_arch(
        # SlimVM is implemented only on amd64.
        amd64 = ["//pkg/sentry/platform/slimvm"],
        default = [],
    ),
)

go_test(
    name = "platforms_test",
    size = "small",
    srcs = ["platforms_test.go"],
    embed = [":platforms"],
    deps = [
        "//pkg/sentry/platform",
        "//pkg/sentry/platform/platformdesc",
    ],
)
