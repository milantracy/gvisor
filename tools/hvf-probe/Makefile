# Phase 0 Hypervisor.framework probes. macOS on Apple Silicon only.
#
#   make            build and ad-hoc sign every probe
#   make run-NAME   build, sign and run one probe
#   make run        run every probe
#
# Ad-hoc signing with the com.apple.security.hypervisor entitlement is
# enough; no developer account is needed.

CC      ?= clang
CFLAGS  ?= -O2 -g -Wall -Wextra -Werror -std=c11
CFLAGS  += -arch arm64
LDFLAGS += -arch arm64 -framework Hypervisor

PROBES  := vcpu_run vcpu_lifecycle vcpu_cancel vcpu_signal vm_map mem_release tlb_bounce handoff fp_trap sanity inguest el1go el1linux
OUT     := out
COMMON  := $(OUT)/probe.o $(OUT)/vectors.o $(OUT)/guest_loops.o

# Arguments per run; a probe with several entries runs once per entry, each
# in a new process.
MODES_vcpu_lifecycle := cost leak leak-one
MODES_vm_map := main eof truncate munmap reserve
MODES_mem_release := anon file shm acct cost

all: $(addprefix $(OUT)/,$(PROBES))

$(OUT):
	mkdir -p $@

$(OUT)/%.o: %.c probe.h | $(OUT)
	$(CC) $(CFLAGS) -c -o $@ $<

$(OUT)/%.o: %.S | $(OUT)
	$(CC) -arch arm64 -c -o $@ $<

$(OUT)/%: $(OUT)/%.o $(COMMON) hvf.entitlements
	$(CC) $(LDFLAGS) -o $@ $(filter %.o,$^)
	codesign -f -s - --entitlements hvf.entitlements $@

# filewrite-hang has no VM. Only the modes that return run here: the mode
# "samepage" leaves a process that cannot be removed.
MODES_filewrite-hang := near disjoint

run-%: $(OUT)/%
	@for m in $(or $(MODES_$*),""); do echo "+ ./$< $$m"; ./$< $$m || exit 1; done

run: $(addprefix run-,$(PROBES))

clean:
	rm -rf $(OUT)

.PHONY: all run clean
.PRECIOUS: $(OUT)/%.o

# The test program of el1go: a static linux/arm64 Go program.
$(OUT)/el1go-guest: el1go/guest/main.go | $(OUT)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o $@ ./el1go/guest

run-el1go: $(OUT)/el1go $(OUT)/el1go-guest
	./$(OUT)/el1go $(OUT)/el1go-guest

# A Go program at EL1 that runs an application at EL0.
$(OUT)/el1go-kernel: el1go/kernel/main.go el1go/kernel/el1_arm64.s | $(OUT)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o $@ ./el1go/kernel

run-el1go-kernel: $(OUT)/el1go $(OUT)/el1go-kernel
	./$(OUT)/el1go $(OUT)/el1go-kernel

# A Go program at EL1 that uses signals and faults.
$(OUT)/el1go-signals: el1go/signals/main.go | $(OUT)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o $@ ./el1go/signals

run-el1go-signals: $(OUT)/el1go $(OUT)/el1go-signals
	./$(OUT)/el1go $(OUT)/el1go-signals

# Probe 13. The Go test programs of el1go also run on el1linux.
run-el1linux: $(OUT)/el1linux $(OUT)/el1go-guest $(OUT)/el1go-signals
	./$(OUT)/el1linux $(OUT)/el1go-guest
	./$(OUT)/el1linux $(OUT)/el1go-signals

# The Sentry for linux/arm64 with the skeleton platform "el1". GVISOR_GO is
# a checkout of the "go" branch of gVisor, at the commit that the patch
# names.
GVISOR_GO ?= ../../../gvisor-gobranch
$(OUT)/el1linux-sentry: el1linux/sentry-el1.patch | $(OUT)
	cd $(GVISOR_GO) && (git apply --check $(CURDIR)/el1linux/sentry-el1.patch 2>/dev/null && git apply $(CURDIR)/el1linux/sentry-el1.patch || true)
	cd $(GVISOR_GO) && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o $(CURDIR)/$@ ./runsc/cmd/sentry

# The tests of the platform "el1": an application at EL0 under the test
# binary at EL1.
$(OUT)/el1-platform.test: el1linux/sentry-el1.patch | $(OUT)
	cd $(GVISOR_GO) && (git apply --check $(CURDIR)/el1linux/sentry-el1.patch 2>/dev/null && git apply $(CURDIR)/el1linux/sentry-el1.patch || true)
	cd $(GVISOR_GO) && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -o $(CURDIR)/$@ ./pkg/sentry/platform/el1

run-el1-platform: $(OUT)/el1linux $(OUT)/el1-platform.test
	./$(OUT)/el1linux $(OUT)/el1-platform.test -test.v -test.bench . -test.cpu 1,4

# A container: the Sentry at EL1 with an application at EL0. The root file
# system is an EROFS image with one Go program.
$(OUT)/hello.erofs: el1linux/hello/main.go el1linux/mkerofs.py | $(OUT)
	mkdir -p $(OUT)/rootfs-hello/bin $(OUT)/rootfs-hello/tmp $(OUT)/rootfs-hello/etc
	cd el1linux/hello && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o $(CURDIR)/$(OUT)/rootfs-hello/bin/hello main.go
	python3 -I el1linux/mkerofs.py $(OUT)/rootfs-hello $@

run-el1linux-container: $(OUT)/el1linux $(OUT)/el1linux-sentry $(OUT)/hello.erofs
	python3 -I el1linux/run.py $(OUT)/el1linux $(OUT)/el1linux-sentry $(OUT)/run $(OUT)/hello.erofs /bin/hello

run-el1linux-sentry: $(OUT)/el1linux $(OUT)/el1linux-sentry
	python3 -I el1linux/boot.py $(CURDIR)/$(OUT)/el1linux $(CURDIR)/$(OUT)/el1linux-sentry $(CURDIR)/$(OUT)/el1linux-boot
