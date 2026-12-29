package controller

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	timeout   = time.Second * 10
	interval  = time.Millisecond * 250
	labelTrue = "true"
)

var _ = Describe("upgradePreflightScript", func() {
	// These tests drive the actual shell script with synthetic
	// /etc/kairos-release files in a temp directory (via env-var overrides),
	// so we're testing real behaviour rather than literal script content.

	type files struct {
		targetKairos, targetOS, hostKairos, hostOS string
	}

	// runScript runs the preflight script with the given files mapped in via
	// env vars (empty path => omit the file). Returns the contents of the
	// termination-log file (or "" if not written).
	runScript := func(f files) string {
		tmpDir := GinkgoT().TempDir()
		writeMaybe := func(name, content string) string {
			if content == "" {
				return filepath.Join(tmpDir, name+"-DOES-NOT-EXIST")
			}
			p := filepath.Join(tmpDir, name)
			Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
			return p
		}

		termLog := filepath.Join(tmpDir, "termination-log")

		cmd := exec.Command("/bin/sh", "-c", upgradePreflightScript())
		cmd.Env = append(
			os.Environ(),
			"TARGET_KAIROS_RELEASE="+writeMaybe("target-kairos", f.targetKairos),
			"TARGET_OS_RELEASE="+writeMaybe("target-os", f.targetOS),
			"HOST_KAIROS_RELEASE="+writeMaybe("host-kairos", f.hostKairos),
			"HOST_OS_RELEASE="+writeMaybe("host-os", f.hostOS),
			"TERMINATION_LOG="+termLog,
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "script must always exit 0: %s", string(out))

		msg, readErr := os.ReadFile(termLog)
		if os.IsNotExist(readErr) {
			return ""
		}
		Expect(readErr).NotTo(HaveOccurred())
		return string(msg)
	}

	const matchingRelease = `KAIROS_VERSION="v4.1.0"
KAIROS_SOFTWARE_VERSION="v1.34.7+k3s1"
KAIROS_SOFTWARE_VERSION_PREFIX="k3s"
`
	const differentRelease = `KAIROS_VERSION="v4.2.0"
KAIROS_SOFTWARE_VERSION="v1.34.7+k3s1"
KAIROS_SOFTWARE_VERSION_PREFIX="k3s"
`
	const osReleaseWithoutKairos = `NAME="Generic Linux"
VERSION="1.0"
ID=generic
`

	It("skips when both kairos-release files have matching KAIROS_* values", func() {
		msg := runScript(files{
			targetKairos: matchingRelease,
			hostKairos:   matchingRelease,
		})
		Expect(msg).To(ContainSubstring("node is already at"))
		Expect(msg).To(ContainSubstring("v4.1.0"))
	})

	It("proceeds when KAIROS_VERSION differs between target and host", func() {
		msg := runScript(files{
			targetKairos: differentRelease,
			hostKairos:   matchingRelease,
		})
		Expect(msg).To(BeEmpty(), "different versions must NOT trigger a skip")
	})

	It("proceeds when the target side has no readable KAIROS_VERSION (target falls back to os-release without KAIROS_*)", func() {
		// This is the bug Copilot flagged: if both sides fall back to
		// os-release files that lack KAIROS_*, get_version returns "" for
		// both, and a naive equality check would skip the upgrade.
		msg := runScript(files{
			targetOS: osReleaseWithoutKairos,
			hostOS:   osReleaseWithoutKairos,
		})
		Expect(msg).To(BeEmpty(),
			"two unknown versions must NOT compare equal and trigger a wrongful skip")
	})

	It("proceeds when only the target side lacks KAIROS_VERSION", func() {
		msg := runScript(files{
			targetOS:   osReleaseWithoutKairos,
			hostKairos: matchingRelease,
		})
		Expect(msg).To(BeEmpty())
	})

	It("proceeds when only the host side lacks KAIROS_VERSION", func() {
		msg := runScript(files{
			targetKairos: matchingRelease,
			hostOS:       osReleaseWithoutKairos,
		})
		Expect(msg).To(BeEmpty())
	})

	It("proceeds when no files exist at all", func() {
		msg := runScript(files{})
		Expect(msg).To(BeEmpty())
	})

	It("falls back from kairos-release to os-release when kairos-release is missing", func() {
		// os-release on a Kairos host CAN carry KAIROS_* — exercise that path.
		msg := runScript(files{
			targetOS:   matchingRelease,
			hostKairos: matchingRelease,
		})
		Expect(msg).To(ContainSubstring("node is already at"))
	})
})

var _ = Describe("generateUpgradeCommand version gate", func() {
	// The upgrade script, not the preflight, is what actually decides whether
	// kairos-agent runs: the preflight can only say "skip", and when it says
	// "proceed" the upgrade script still re-checks the versions. These tests
	// drive the real script with synthetic release files and with `mount` and
	// `kairos-agent` stubbed on PATH, so we observe what the script does
	// rather than what it says.

	type gateFiles struct {
		targetKairos, targetOS, hostKairos, hostOS string
	}

	type gateResult struct {
		output       string
		ranUpgrade   bool
		saidUpToDate bool
	}

	runUpgradeWithSpec := func(spec kairosiov1alpha1.NodeOpUpgradeSpec, f gateFiles) gateResult {
		tmpDir := GinkgoT().TempDir()
		writeMaybe := func(name, content string) string {
			if content == "" {
				return filepath.Join(tmpDir, name+"-DOES-NOT-EXIST")
			}
			p := filepath.Join(tmpDir, name)
			Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
			return p
		}

		// Stub out the commands the script would otherwise run for real.
		binDir := filepath.Join(tmpDir, "bin")
		Expect(os.MkdirAll(binDir, 0o755)).To(Succeed())
		marker := filepath.Join(tmpDir, "upgrade-ran")
		Expect(os.WriteFile(filepath.Join(binDir, "mount"),
			[]byte("#!/bin/sh\nexit 0\n"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "mkdir"),
			[]byte("#!/bin/sh\nexit 0\n"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "kairos-agent"),
			[]byte("#!/bin/sh\necho \"$@\" >> \""+marker+"\"\nexit 0\n"), 0o755)).To(Succeed())

		reconciler := &NodeOpUpgradeReconciler{}
		command := reconciler.generateUpgradeCommand(&kairosiov1alpha1.NodeOpUpgrade{Spec: spec})
		Expect(command).To(HaveLen(3))

		cmd := exec.Command(command[0], command[1], command[2])
		cmd.Env = append(
			os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TMPDIR="+tmpDir,
			"TARGET_KAIROS_RELEASE="+writeMaybe("target-kairos", f.targetKairos),
			"TARGET_OS_RELEASE="+writeMaybe("target-os", f.targetOS),
			"HOST_KAIROS_RELEASE="+writeMaybe("host-kairos", f.hostKairos),
			"HOST_OS_RELEASE="+writeMaybe("host-os", f.hostOS),
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "script must exit 0: %s", string(out))

		_, statErr := os.Stat(marker)
		return gateResult{
			output:       string(out),
			ranUpgrade:   statErr == nil,
			saidUpToDate: strings.Contains(string(out), "Up to date"),
		}
	}

	runUpgrade := func(f gateFiles) gateResult {
		return runUpgradeWithSpec(kairosiov1alpha1.NodeOpUpgradeSpec{}, f)
	}

	const gateMatching = `KAIROS_VERSION="v4.1.0"
KAIROS_SOFTWARE_VERSION="v1.34.7+k3s1"
KAIROS_SOFTWARE_VERSION_PREFIX="k3s"
`
	const gateDifferent = `KAIROS_VERSION="v4.2.0"
KAIROS_SOFTWARE_VERSION="v1.34.7+k3s1"
KAIROS_SOFTWARE_VERSION_PREFIX="k3s"
`
	const gateNoKairos = `NAME="Generic Linux"
VERSION="1.0"
ID=generic
`

	It("skips the upgrade when both sides report the same version", func() {
		r := runUpgrade(gateFiles{targetKairos: gateMatching, hostKairos: gateMatching})
		Expect(r.saidUpToDate).To(BeTrue(), r.output)
		Expect(r.ranUpgrade).To(BeFalse(), "kairos-agent must not run: %s", r.output)
	})

	It("runs the upgrade when the versions differ", func() {
		r := runUpgrade(gateFiles{targetKairos: gateDifferent, hostKairos: gateMatching})
		Expect(r.ranUpgrade).To(BeTrue(), r.output)
	})

	It("runs the upgrade when neither side reports a KAIROS_VERSION", func() {
		// Two unknown versions must not compare equal. The preflight already
		// guards this and answers "proceed"; the upgrade script has to agree,
		// otherwise the Pod exits 0 without upgrading and the node is
		// recorded as successfully upgraded.
		r := runUpgrade(gateFiles{targetOS: gateNoKairos, hostOS: gateNoKairos})
		Expect(r.saidUpToDate).To(BeFalse(),
			"two unknown versions must not be read as up to date: %s", r.output)
		Expect(r.ranUpgrade).To(BeTrue(), r.output)
	})

	It("runs the upgrade when no release file exists at all", func() {
		r := runUpgrade(gateFiles{})
		Expect(r.ranUpgrade).To(BeTrue(), r.output)
	})

	It("runs the upgrade when only the host side lacks KAIROS_VERSION", func() {
		r := runUpgrade(gateFiles{targetKairos: gateMatching, hostOS: gateNoKairos})
		Expect(r.ranUpgrade).To(BeTrue(), r.output)
	})

	It("falls back to os-release when kairos-release carries no KAIROS_VERSION", func() {
		// A kairos-release that exists but is empty must not pin the answer
		// to "unknown" when os-release does carry the variables.
		r := runUpgrade(gateFiles{
			targetKairos: gateNoKairos, targetOS: gateMatching,
			hostKairos: gateNoKairos, hostOS: gateMatching,
		})
		Expect(r.saidUpToDate).To(BeTrue(), r.output)
		Expect(r.ranUpgrade).To(BeFalse(), r.output)
	})

	It("upgrades the recovery partition even when the active partition matches", func() {
		// The versions come from the host's active system. They say nothing
		// about the recovery partition, so they must not gate a recovery
		// upgrade: bringing recovery in line with an already-upgraded active
		// partition is exactly what upgradeRecovery is for.
		r := runUpgradeWithSpec(kairosiov1alpha1.NodeOpUpgradeSpec{
			UpgradeRecovery: asBool(true),
			UpgradeActive:   asBool(false),
		}, gateFiles{targetKairos: gateMatching, hostKairos: gateMatching})
		Expect(r.saidUpToDate).To(BeFalse(), r.output)
		Expect(r.ranUpgrade).To(BeTrue(), r.output)
		Expect(r.output).To(ContainSubstring("--recovery"))
	})

	It("upgrades both partitions even when the active partition matches", func() {
		r := runUpgradeWithSpec(kairosiov1alpha1.NodeOpUpgradeSpec{
			UpgradeRecovery: asBool(true),
			UpgradeActive:   asBool(true),
		}, gateFiles{targetKairos: gateMatching, hostKairos: gateMatching})
		Expect(r.saidUpToDate).To(BeFalse(), r.output)
		Expect(r.output).To(ContainSubstring("--recovery"))
	})

	It("still runs the upgrade under force when the versions match", func() {
		r := runUpgradeWithSpec(kairosiov1alpha1.NodeOpUpgradeSpec{
			Force: asBool(true),
		}, gateFiles{targetKairos: gateMatching, hostKairos: gateMatching})
		Expect(r.saidUpToDate).To(BeFalse(), r.output)
		Expect(r.ranUpgrade).To(BeTrue(), r.output)
	})
})

var _ = Describe("generateUpgradeCommand upgrade source", func() {
	// Kubernetes mounts pod-specific files over the image's /etc/resolv.conf,
	// /etc/hosts and /etc/hostname. The upgrade must copy the image's own
	// files, so kairos-agent reads from a plain (non-recursive) bind mount of
	// the container's root, which shows the root filesystem without anything
	// mounted on top of it. These tests run the real script with `mount`,
	// `mkdir` and `kairos-agent` stubbed on PATH. The `mount --bind` stub fills
	// the bind point with the given image files, standing in for the image's
	// root.

	// fullImage ships all three files Kubernetes mounts over.
	fullImage := map[string]string{
		"etc/resolv.conf": "nameserver 192.0.2.53\n",
		"etc/hosts":       "127.0.0.1 localhost\n",
		"etc/hostname":    "image-host\n",
	}

	type run struct {
		output    string
		err       error
		calls     []string
		bindPoint string
	}

	runScriptWithImage := func(spec kairosiov1alpha1.NodeOpUpgradeSpec, image map[string]string, bindExit int) run {
		tmpDir := GinkgoT().TempDir()
		imageDir := filepath.Join(tmpDir, "image")
		Expect(os.MkdirAll(imageDir, 0o755)).To(Succeed())
		for rel, content := range image {
			p := filepath.Join(imageDir, rel)
			Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
			if target, ok := strings.CutPrefix(content, "symlink:"); ok {
				Expect(os.Symlink(target, p)).To(Succeed())
				continue
			}
			Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
		}
		binDir := filepath.Join(tmpDir, "bin")
		Expect(os.MkdirAll(binDir, 0o755)).To(Succeed())
		callLog := filepath.Join(tmpDir, "calls")
		Expect(os.WriteFile(filepath.Join(binDir, "mount"), []byte(fmt.Sprintf(
			"#!/bin/sh\necho \"mount $*\" >> \"%s\"\n"+
				"if [ \"$1\" = --bind ]; then [ %d -eq 0 ] || exit %d; cp -a \"%s/.\" \"$3\"; fi\nexit 0\n",
			callLog, bindExit, bindExit, imageDir,
		)), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "mkdir"), []byte(fmt.Sprintf(
			"#!/bin/sh\necho \"mkdir $*\" >> \"%s\"\n", callLog,
		)), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(binDir, "kairos-agent"), []byte(fmt.Sprintf(
			"#!/bin/sh\necho \"kairos-agent $*\" >> \"%s\"\n", callLog,
		)), 0o755)).To(Succeed())

		spec.Force = asBool(true)
		reconciler := &NodeOpUpgradeReconciler{}
		command := reconciler.generateUpgradeCommand(&kairosiov1alpha1.NodeOpUpgrade{Spec: spec})
		Expect(command).To(HaveLen(3))

		tmpRoot := filepath.Join(tmpDir, "tmp")
		Expect(os.MkdirAll(tmpRoot, 0o755)).To(Succeed())
		cmd := exec.Command(command[0], command[1], command[2])
		cmd.Env = append(
			os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TMPDIR="+tmpRoot,
		)
		out, err := cmd.CombinedOutput()

		r := run{output: string(out), err: err}
		if data, readErr := os.ReadFile(callLog); readErr == nil {
			r.calls = strings.Split(strings.TrimSpace(string(data)), "\n")
		}
		for _, c := range r.calls {
			if rest, ok := strings.CutPrefix(c, "mount --bind / "); ok {
				r.bindPoint = rest
			}
		}
		return r
	}

	runScript := func(spec kairosiov1alpha1.NodeOpUpgradeSpec, bindExit int) run {
		return runScriptWithImage(spec, fullImage, bindExit)
	}

	agentCalls := func(calls []string) []string {
		var out []string
		for _, c := range calls {
			if strings.HasPrefix(c, "kairos-agent ") {
				out = append(out, c)
			}
		}
		return out
	}

	It("copies from a non-recursive bind mount of / instead of from / itself", func() {
		r := runScript(kairosiov1alpha1.NodeOpUpgradeSpec{}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		Expect(r.bindPoint).NotTo(BeEmpty(), "expected `mount --bind / <dir>`, calls: %v", r.calls)
		Expect(r.calls).NotTo(ContainElement(HavePrefix("mount --rbind / ")))

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(1), "calls: %v", r.calls)
		Expect(agents[0]).To(MatchRegexp(`--source dir:` + regexp.QuoteMeta(r.bindPoint) + `( |$)`))
	})

	It("binds / before running kairos-agent", func() {
		r := runScript(kairosiov1alpha1.NodeOpUpgradeSpec{}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		bindIdx, agentIdx := -1, -1
		for i, c := range r.calls {
			if strings.HasPrefix(c, "mount --bind / ") && bindIdx < 0 {
				bindIdx = i
			}
			if strings.HasPrefix(c, "kairos-agent ") && agentIdx < 0 {
				agentIdx = i
			}
		}
		Expect(bindIdx).To(BeNumerically(">=", 0), "calls: %v", r.calls)
		Expect(agentIdx).To(BeNumerically(">", bindIdx), "calls: %v", r.calls)
	})

	It("mounts the host's OEM before running kairos-agent, so the next boot entry reaches the host", func() {
		r := runScript(kairosiov1alpha1.NodeOpUpgradeSpec{}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		oemIdx, agentIdx := -1, -1
		for i, c := range r.calls {
			if c == "mount --rbind /host/oem /oem" && oemIdx < 0 {
				oemIdx = i
			}
			if strings.HasPrefix(c, "kairos-agent ") && agentIdx < 0 {
				agentIdx = i
			}
		}
		Expect(r.calls).To(ContainElement("mkdir -p /oem"))
		Expect(oemIdx).To(BeNumerically(">=", 0), "calls: %v", r.calls)
		Expect(agentIdx).To(BeNumerically(">", oemIdx), "calls: %v", r.calls)
	})

	It("uses the bind mount for both invocations when upgrading both partitions", func() {
		r := runScript(kairosiov1alpha1.NodeOpUpgradeSpec{
			UpgradeActive:   asBool(true),
			UpgradeRecovery: asBool(true),
		}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(2), "calls: %v", r.calls)
		Expect(agents[0]).To(MatchRegexp(`--recovery --source dir:` + regexp.QuoteMeta(r.bindPoint) + `( |$)`))
		Expect(agents[1]).To(MatchRegexp(`--source dir:` + regexp.QuoteMeta(r.bindPoint) + `( |$)`))
	})

	// When the image lacks one of these files, the container runtime creates
	// an empty file in the container's writable layer to mount the pod's copy
	// onto, and the bind mount shows that empty file. Copying it would leave
	// an empty file where a fresh install has none, which would stop systemd's
	// tmpfiles from creating the /etc/resolv.conf symlink at boot on images
	// that rely on it.
	It("copies all three files when the image ships them with content", func() {
		r := runScript(kairosiov1alpha1.NodeOpUpgradeSpec{}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(1), "calls: %v", r.calls)
		Expect(agents[0]).NotTo(ContainSubstring("--exclude-path"))
	})

	It("leaves out a file that is empty in the image view", func() {
		image := map[string]string{
			"etc/resolv.conf": "",
			"etc/hosts":       fullImage["etc/hosts"],
			"etc/hostname":    fullImage["etc/hostname"],
		}
		r := runScriptWithImage(kairosiov1alpha1.NodeOpUpgradeSpec{}, image, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(1), "calls: %v", r.calls)
		Expect(agents[0]).To(HaveSuffix(" --exclude-path /etc/resolv.conf"))
	})

	It("leaves out all three files when the image has none of them", func() {
		r := runScriptWithImage(kairosiov1alpha1.NodeOpUpgradeSpec{}, map[string]string{}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(1), "calls: %v", r.calls)
		Expect(agents[0]).To(HaveSuffix(
			" --exclude-path /etc/resolv.conf --exclude-path /etc/hosts --exclude-path /etc/hostname"))
	})

	// The check is on the entry itself. An image that ships one of the files
	// as a symlink gets the symlink copied as is, whatever its target holds
	// in the bind mount: a relative target resolves to the empty file the
	// runtime creates when it follows the link to mount the pod's copy, and
	// an absolute one resolves against the pod's /run, which is the host's.
	It("copies a symlink whose target is missing", func() {
		image := map[string]string{
			"etc/resolv.conf": "symlink:../run/systemd/resolve/stub-resolv.conf",
			"etc/hosts":       fullImage["etc/hosts"],
			"etc/hostname":    fullImage["etc/hostname"],
		}
		r := runScriptWithImage(kairosiov1alpha1.NodeOpUpgradeSpec{}, image, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(1), "calls: %v", r.calls)
		Expect(agents[0]).NotTo(ContainSubstring("--exclude-path"))
	})

	It("copies a symlink whose target is empty", func() {
		image := map[string]string{
			"etc/resolv.conf":                      "symlink:../run/systemd/resolve/stub-resolv.conf",
			"run/systemd/resolve/stub-resolv.conf": "",
			"etc/hosts":                            fullImage["etc/hosts"],
			"etc/hostname":                         fullImage["etc/hostname"],
		}
		r := runScriptWithImage(kairosiov1alpha1.NodeOpUpgradeSpec{}, image, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(1), "calls: %v", r.calls)
		Expect(agents[0]).NotTo(ContainSubstring("--exclude-path"))
	})

	It("puts user ExcludePaths after the automatic ones, on every invocation", func() {
		r := runScriptWithImage(kairosiov1alpha1.NodeOpUpgradeSpec{
			UpgradeActive:   asBool(true),
			UpgradeRecovery: asBool(true),
			ExcludePaths:    []string{"/opt/keep"},
		}, map[string]string{"etc/hosts": "x\n", "etc/hostname": "y\n"}, 0)
		Expect(r.err).NotTo(HaveOccurred(), r.output)

		agents := agentCalls(r.calls)
		Expect(agents).To(HaveLen(2), "calls: %v", r.calls)
		for _, a := range agents {
			Expect(a).To(HaveSuffix(" --exclude-path /etc/resolv.conf --exclude-path /opt/keep"))
		}
	})

	It("does not run kairos-agent when the bind mount fails", func() {
		r := runScript(kairosiov1alpha1.NodeOpUpgradeSpec{}, 1)
		Expect(r.err).To(HaveOccurred(), r.output)
		Expect(agentCalls(r.calls)).To(BeEmpty(), "calls: %v", r.calls)
	})
})

var _ = Describe("buildUpgradePreflight", func() {
	It("returns no preflight when force is set", func() {
		Expect(buildUpgradePreflight(&kairosiov1alpha1.NodeOpUpgrade{
			Spec: kairosiov1alpha1.NodeOpUpgradeSpec{Force: asBool(true)},
		})).To(BeNil())
	})

	It("returns no preflight when the recovery partition is upgraded", func() {
		// The preflight only knows the host's active version, so it would
		// skip nodes whose recovery partition still needs the new image.
		Expect(buildUpgradePreflight(&kairosiov1alpha1.NodeOpUpgrade{
			Spec: kairosiov1alpha1.NodeOpUpgradeSpec{UpgradeRecovery: asBool(true)},
		})).To(BeNil())
	})

	It("returns a preflight for a plain active upgrade", func() {
		Expect(buildUpgradePreflight(&kairosiov1alpha1.NodeOpUpgrade{})).NotTo(BeNil())
	})
})

// reconcileNodeOpUpgrade is a helper that reconciles a NodeOpUpgrade and returns the resulting NodeOp
func reconcileNodeOpUpgrade(ctx context.Context, k8sClient client.Client,
	nodeOpUpgradeName string,
) (*kairosiov1alpha1.NodeOp, error) {
	controllerReconciler := &NodeOpUpgradeReconciler{
		Client: k8sClient,
		Scheme: k8sClient.Scheme(),
	}

	_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      nodeOpUpgradeName,
			Namespace: "default",
		},
	})
	if err != nil {
		return nil, err
	}

	nodeOp := &kairosiov1alpha1.NodeOp{}
	err = k8sClient.Get(ctx, types.NamespacedName{
		Name:      nodeOpUpgradeName,
		Namespace: "default",
	}, nodeOp)
	return nodeOp, err
}

var _ = Describe("NodeOpUpgrade Controller", func() {
	Context("When reconciling a NodeOpUpgrade resource", func() {
		var (
			nodeOpUpgradeName string
			nodeOpUpgrade     *kairosiov1alpha1.NodeOpUpgrade
			ctx               context.Context
			createdNodeNames  []string
		)

		BeforeEach(func() {
			ctx = context.Background()
			// Generate a unique name for this test
			nodeOpUpgradeName = fmt.Sprintf("test-nodeopupgrade-%d", time.Now().UnixNano())
			createdNodeNames = []string{}

			// Create a basic NodeOpUpgrade resource
			nodeOpUpgrade = &kairosiov1alpha1.NodeOpUpgrade{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
					Image:           "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
					UpgradeActive:   asBool(true),
					UpgradeRecovery: asBool(false),
					Force:           asBool(false),
					Concurrency:     1,
					StopOnFailure:   asBool(false),
				},
			}
		})

		AfterEach(func() {
			// Clean up NodeOpUpgrade
			nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeOpUpgradeName, Namespace: "default"}, nodeOpUpgrade)
			if err == nil {
				Expect(k8sClient.Delete(ctx, nodeOpUpgrade)).To(Succeed())
			}

			// Clean up any created NodeOp resources
			nodeOpList := &kairosiov1alpha1.NodeOpList{}
			Expect(k8sClient.List(ctx, nodeOpList, client.InNamespace("default"))).To(Succeed())
			for _, nodeOp := range nodeOpList.Items {
				if strings.Contains(nodeOp.Name, nodeOpUpgradeName) {
					// Add propagation policy to delete child resources
					propagationPolicy := metav1.DeletePropagationBackground
					deleteOpts := &client.DeleteOptions{
						PropagationPolicy: &propagationPolicy,
					}
					Expect(k8sClient.Delete(ctx, &nodeOp, deleteOpts)).To(Succeed())
				}
			}

			// Clean up any created corev1.Node resources
			for _, nodeName := range createdNodeNames {
				node := &corev1.Node{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)
				if err == nil {
					_ = k8sClient.Delete(ctx, node)
				}
			}
		})

		It("should create a NodeOp resource when NodeOpUpgrade is created", func() {
			By("Creating the NodeOpUpgrade resource")
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying that a NodeOp was created")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())

			By("Verifying NodeOp has correct configuration")
			Expect(nodeOp.Spec.Image).To(Equal(nodeOpUpgrade.Spec.Image))
			Expect(nodeOp.Spec.Concurrency).To(Equal(nodeOpUpgrade.Spec.Concurrency))
			Expect(nodeOp.Spec.StopOnFailure).To(Equal(nodeOpUpgrade.Spec.StopOnFailure))
			Expect(nodeOp.Spec.NodeSelector).To(Equal(nodeOpUpgrade.Spec.NodeSelector))
			Expect(nodeOp.Spec.HostMountPath).To(Equal("/host"))
			Expect(*nodeOp.Spec.Cordon).To(BeTrue())
			Expect(*nodeOp.Spec.RebootOnSuccess).To(BeTrue())
			Expect(nodeOp.Spec.DrainOptions).NotTo(BeNil())
			Expect(*nodeOp.Spec.DrainOptions.Enabled).To(BeTrue())

			By("Verifying NodeOp has correct labels")
			Expect(nodeOp.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "nodeopupgrade-controller"))
			Expect(nodeOp.Labels).To(HaveKeyWithValue("nodeopupgrade.kairos.io/name", nodeOpUpgradeName))

			By("Verifying NodeOp has correct owner reference")
			Expect(nodeOp.OwnerReferences).To(HaveLen(1))
			Expect(nodeOp.OwnerReferences[0].Kind).To(Equal("NodeOpUpgrade"))
			Expect(nodeOp.OwnerReferences[0].Name).To(Equal(nodeOpUpgradeName))

			By("Verifying NodeOpUpgrade status is updated")
			updatedNodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, updatedNodeOpUpgrade)).To(Succeed())
			Expect(updatedNodeOpUpgrade.Status.Phase).To(Equal("Initializing"))
		})

		It("should pass ImagePullSecrets from NodeOpUpgrade to created NodeOp", func() {
			By("Creating a NodeOpUpgrade with ImagePullSecrets")
			nodeOpUpgradeWithSecrets := &kairosiov1alpha1.NodeOpUpgrade{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-imagepull", nodeOpUpgradeName),
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
					Image:           "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
					UpgradeActive:   asBool(true),
					UpgradeRecovery: asBool(false),
					Force:           asBool(false),
					Concurrency:     1,
					StopOnFailure:   asBool(false),
					ImagePullSecrets: []corev1.LocalObjectReference{
						{Name: "registry-secret"},
						{Name: "docker-secret"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nodeOpUpgradeWithSecrets)).To(Succeed())

			// Cleanup this test's NodeOpUpgrade
			DeferCleanup(func() {
				Eventually(func() error {
					return k8sClient.Delete(ctx, nodeOpUpgradeWithSecrets)
				}, timeout, interval).Should(Succeed())
			})

			By("Reconciling the created NodeOpUpgrade")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeWithSecrets.Name,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying that a NodeOp was created with correct ImagePullSecrets")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeWithSecrets.Name,
				Namespace: "default",
			}, nodeOp)).To(Succeed())

			By("Verifying NodeOp has correct ImagePullSecrets")
			Expect(nodeOp.Spec.ImagePullSecrets).To(HaveLen(2))
			Expect(nodeOp.Spec.ImagePullSecrets).To(ContainElement(corev1.LocalObjectReference{Name: "registry-secret"}))
			Expect(nodeOp.Spec.ImagePullSecrets).To(ContainElement(corev1.LocalObjectReference{Name: "docker-secret"}))

			By("Verifying NodeOp has other correct configuration")
			Expect(nodeOp.Spec.Image).To(Equal(nodeOpUpgradeWithSecrets.Spec.Image))
			Expect(nodeOp.Spec.Concurrency).To(Equal(nodeOpUpgradeWithSecrets.Spec.Concurrency))
			Expect(nodeOp.Spec.StopOnFailure).To(Equal(nodeOpUpgradeWithSecrets.Spec.StopOnFailure))
			Expect(nodeOp.Spec.NodeSelector).To(Equal(nodeOpUpgradeWithSecrets.Spec.NodeSelector))
		})

		It("should pass UncordonOnFailure from NodeOpUpgrade to created NodeOp", func() {
			By("Creating a NodeOpUpgrade with UncordonOnFailure enabled")
			nodeOpUpgradeWithUncordon := &kairosiov1alpha1.NodeOpUpgrade{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-uncordon", nodeOpUpgradeName),
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
					Image:             "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
					UncordonOnFailure: asBool(true),
				},
			}
			Expect(k8sClient.Create(ctx, nodeOpUpgradeWithUncordon)).To(Succeed())
			DeferCleanup(func() {
				Eventually(func() error {
					return k8sClient.Delete(ctx, nodeOpUpgradeWithUncordon)
				}, timeout, interval).Should(Succeed())
			})

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeWithUncordon.Name)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the NodeOp carries the same UncordonOnFailure value")
			Expect(nodeOp.Spec.UncordonOnFailure).NotTo(BeNil())
			Expect(*nodeOp.Spec.UncordonOnFailure).To(BeTrue())
		})

		It("should default UncordonOnFailure to false on the NodeOp when not set on the NodeOpUpgrade", func() {
			By("Creating a NodeOpUpgrade without UncordonOnFailure")
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the NodeOp resolves UncordonOnFailure to false (preserving the safe default)")
			Expect(getBool(nodeOp.Spec.UncordonOnFailure, UncordonOnFailureDefault)).To(BeFalse())
		})

		It("should pass JobTTLSecondsAfterFinished from NodeOpUpgrade to created NodeOp", func() {
			nodeOpUpgrade.Spec.JobTTLSecondsAfterFinished = ptr(int32(3600))
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			Expect(nodeOp.Spec.JobTTLSecondsAfterFinished).To(HaveValue(Equal(int32(3600))))
		})

		It("should leave JobTTLSecondsAfterFinished unset on the NodeOp when not set on the NodeOpUpgrade", func() {
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			Expect(nodeOp.Spec.JobTTLSecondsAfterFinished).To(BeNil())
		})

		It("should reject a negative JobTTLSecondsAfterFinished", func() {
			nodeOpUpgrade.Spec.JobTTLSecondsAfterFinished = ptr(int32(-1))
			err := k8sClient.Create(ctx, nodeOpUpgrade)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), fmt.Sprintf("want Invalid, got %v", err))
		})

		It("should generate correct upgrade command for active partition only", func() {
			By("Creating the NodeOpUpgrade resource with active upgrade only")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
			nodeOpUpgrade.Spec.Force = asBool(false)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())

			Expect(nodeOp.Spec.Command).To(HaveLen(3))
			Expect(nodeOp.Spec.Command[0]).To(Equal("/bin/sh"))
			Expect(nodeOp.Spec.Command[1]).To(Equal("-c"))

			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("kairos-agent upgrade --source \"dir:${UPGRADE_ROOTFS}\""))
			Expect(script).To(ContainSubstring("get_version()"))
			Expect(script).To(ContainSubstring("mount --rbind"))
			Expect(script).NotTo(ContainSubstring("--recovery"))
			Expect(script).NotTo(ContainSubstring("export FORCE=true"))
		})

		It("should generate correct upgrade command for recovery partition only", func() {
			By("Creating the NodeOpUpgrade resource with recovery upgrade only")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(false)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
			nodeOpUpgrade.Spec.Force = asBool(false)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())

			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("kairos-agent upgrade --recovery --source \"dir:${UPGRADE_ROOTFS}\""))
		})

		It("should generate correct upgrade command for both partitions", func() {
			By("Creating the NodeOpUpgrade resource with both upgrades")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
			nodeOpUpgrade.Spec.Force = asBool(false)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command")
			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("# Upgrade recovery partition"))
			Expect(script).To(ContainSubstring("kairos-agent upgrade --recovery --source \"dir:${UPGRADE_ROOTFS}\""))
			Expect(script).To(ContainSubstring("# Upgrade active partition"))
			Expect(script).To(ContainSubstring("kairos-agent upgrade --source \"dir:${UPGRADE_ROOTFS}\""))
		})

		It("should generate correct upgrade command with force enabled", func() {
			By("Creating the NodeOpUpgrade resource with force enabled")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
			nodeOpUpgrade.Spec.Force = asBool(true)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command")
			script := nodeOp.Spec.Command[2]
			Expect(script).NotTo(ContainSubstring("get_version()"))
			Expect(script).To(ContainSubstring("mount --rbind"))
			Expect(script).NotTo(ContainSubstring("--recovery"))
			Expect(script).NotTo(ContainSubstring("export FORCE=true"))
		})

		It("should generate upgrade command with --debug when debug is enabled", func() {
			By("Creating the NodeOpUpgrade resource with debug enabled")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
			nodeOpUpgrade.Spec.Debug = asBool(true)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command uses the global --debug flag")
			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("kairos-agent --debug upgrade --source \"dir:${UPGRADE_ROOTFS}\""))
		})

		It("should generate recovery upgrade command with --debug when debug is enabled", func() {
			By("Creating the NodeOpUpgrade resource with debug enabled and recovery only")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(false)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
			nodeOpUpgrade.Spec.Debug = asBool(true)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command uses the global --debug flag")
			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("kairos-agent --debug upgrade --recovery --source \"dir:${UPGRADE_ROOTFS}\""))
		})

		It("should generate both-partition upgrade command with --debug on each invocation", func() {
			By("Creating the NodeOpUpgrade resource with debug enabled and both partitions")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
			nodeOpUpgrade.Spec.Debug = asBool(true)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command uses the global --debug flag on both invocations")
			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("kairos-agent --debug upgrade --recovery --source \"dir:${UPGRADE_ROOTFS}\""))
			Expect(script).To(ContainSubstring("kairos-agent --debug upgrade --source \"dir:${UPGRADE_ROOTFS}\""))
		})

		It("should not add --debug to the upgrade command when debug is unset", func() {
			By("Creating the NodeOpUpgrade resource without debug set")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the created NodeOpUpgrade")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the generated command does not include --debug")
			script := nodeOp.Spec.Command[2]
			Expect(script).To(ContainSubstring("kairos-agent upgrade --source \"dir:${UPGRADE_ROOTFS}\""))
			Expect(script).NotTo(ContainSubstring("--debug"))
		})

		It("should update NodeOpUpgrade status when NodeOp status changes", func() {
			By("Creating the NodeOpUpgrade resource")
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling to create the NodeOp")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Updating the NodeOp status")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())

			// Simulate NodeOp status update
			nodeOp.Status.Phase = "Running"
			nodeOp.Status.NodeStatuses = map[string]kairosiov1alpha1.NodeStatus{
				"test-node": {
					Phase:   "Running",
					JobName: "test-job",
					Message: "Job is running",
				},
			}
			Expect(k8sClient.Status().Update(ctx, nodeOp)).To(Succeed())

			By("Reconciling again to sync status")
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying NodeOpUpgrade status is updated")
			updatedNodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, updatedNodeOpUpgrade)).To(Succeed())
			Expect(updatedNodeOpUpgrade.Status.Phase).To(Equal("Running"))

			Expect(updatedNodeOpUpgrade.Status.Message).To(Equal("Upgrade operation is running"))
			Expect(updatedNodeOpUpgrade.Status.NodeStatuses).To(HaveKey("test-node"))
			Expect(updatedNodeOpUpgrade.Status.NodeStatuses["test-node"].Phase).To(Equal("Running"))
		})

		It("should drop node statuses the NodeOp no longer reports", func() {
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			}

			_, err := controllerReconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			By("Reporting two nodes on the NodeOp")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, req.NamespacedName, nodeOp)).To(Succeed())
			nodeOp.Status.Phase = "Running"
			nodeOp.Status.NodeStatuses = map[string]kairosiov1alpha1.NodeStatus{
				"node-a": {Phase: "Running", JobName: "job-a"},
				"node-b": {Phase: "Running", JobName: "job-b"},
			}
			Expect(k8sClient.Status().Update(ctx, nodeOp)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &kairosiov1alpha1.NodeOpUpgrade{}
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.Status.NodeStatuses).To(HaveLen(2))

			By("Removing node-b from the NodeOp status")
			Expect(k8sClient.Get(ctx, req.NamespacedName, nodeOp)).To(Succeed())
			delete(nodeOp.Status.NodeStatuses, "node-b")
			Expect(k8sClient.Status().Update(ctx, nodeOp)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.Status.NodeStatuses).To(HaveKey("node-a"))
			Expect(updated.Status.NodeStatuses).NotTo(HaveKey("node-b"))
		})

		It("should not create a new NodeOp if one already exists", func() {
			By("Creating the NodeOpUpgrade resource")
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling to create the NodeOp")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying NodeOp was created")
			nodeOpList := &kairosiov1alpha1.NodeOpList{}
			Expect(k8sClient.List(ctx, nodeOpList, client.InNamespace("default"), client.MatchingLabels{
				"nodeopupgrade.kairos.io/name": nodeOpUpgradeName,
			})).To(Succeed())
			Expect(nodeOpList.Items).To(HaveLen(1))

			By("Reconciling again")
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying only one NodeOp exists")
			err = k8sClient.List(ctx, nodeOpList, client.InNamespace("default"), client.MatchingLabels{
				"nodeopupgrade.kairos.io/name": nodeOpUpgradeName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(nodeOpList.Items).To(HaveLen(1))
		})

		It("does not adopt a NodeOp it does not control", func() {
			By("Creating a NodeOp of the same name that nothing owns")
			foreignNodeOp := &kairosiov1alpha1.NodeOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpSpec{
					Image:   "busybox",
					Command: []string{"/bin/sh", "-c", "echo not-an-upgrade"},
				},
			}
			Expect(k8sClient.Create(ctx, foreignNodeOp)).To(Succeed())

			foreignNodeOp.Status.Phase = "Completed"
			foreignNodeOp.Status.NodeStatuses = map[string]kairosiov1alpha1.NodeStatus{
				"some-node": {Phase: "Completed", JobName: "some-job"},
			}
			Expect(k8sClient.Status().Update(ctx, foreignNodeOp)).To(Succeed())

			By("Creating the NodeOpUpgrade resource")
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling the NodeOpUpgrade")
			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the foreign NodeOp was left alone")
			unchanged := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, unchanged)).To(Succeed())
			Expect(unchanged.Spec.Image).To(Equal("busybox"))
			Expect(unchanged.OwnerReferences).To(BeEmpty())
			Expect(unchanged.Labels).NotTo(HaveKey("nodeopupgrade.kairos.io/name"))

			By("Verifying the upgrade reports the conflict instead of the foreign NodeOp's progress")
			updated := &kairosiov1alpha1.NodeOpUpgrade{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, updated)).To(Succeed())
			Expect(updated.Status.Phase).To(Equal("Failed"))
			Expect(updated.Status.Message).To(ContainSubstring("is not managed by this NodeOpUpgrade"))
			Expect(updated.Status.NodeStatuses).To(BeEmpty())
			Expect(updated.Status.NodeOpName).To(BeEmpty())
		})

		It("starts the upgrade once the NodeOp it does not control is gone", func() {
			By("Creating a NodeOp of the same name that nothing owns")
			foreignNodeOp := &kairosiov1alpha1.NodeOp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpSpec{
					Image:   "busybox",
					Command: []string{"/bin/sh", "-c", "echo not-an-upgrade"},
				},
			}
			Expect(k8sClient.Create(ctx, foreignNodeOp)).To(Succeed())

			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Deleting the foreign NodeOp")
			Expect(k8sClient.Delete(ctx, foreignNodeOp)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				}, &kairosiov1alpha1.NodeOp{}))
			}, timeout, interval).Should(BeTrue())

			By("Reconciling again")
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the upgrade's own NodeOp was created")
			created := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, created)).To(Succeed())
			Expect(created.Spec.Image).To(Equal(nodeOpUpgrade.Spec.Image))
			Expect(created.OwnerReferences).To(HaveLen(1))
			Expect(created.OwnerReferences[0].Kind).To(Equal("NodeOpUpgrade"))

			updated := &kairosiov1alpha1.NodeOpUpgrade{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, updated)).To(Succeed())
			Expect(updated.Status.Phase).To(Equal("Initializing"))
		})

		It("should set RebootOnSuccess correctly based on UpgradeActive", func() {
			By("Creating NodeOpUpgrade with UpgradeActive=true (should reboot)")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying RebootOnSuccess is true when UpgradeActive is true")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())
			Expect(*nodeOp.Spec.RebootOnSuccess).To(BeTrue())

			By("Cleaning up for next test")
			Expect(k8sClient.Delete(ctx, nodeOpUpgrade)).To(Succeed())
			Expect(k8sClient.Delete(ctx, nodeOp)).To(Succeed())

			By("Creating NodeOpUpgrade with UpgradeActive=false (should not reboot)")
			nodeOpUpgrade2Name := fmt.Sprintf("test-nodeopupgrade-noreboot-%d", time.Now().UnixNano())
			nodeOpUpgrade2 := &kairosiov1alpha1.NodeOpUpgrade{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeOpUpgrade2Name,
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
					Image:           "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
					UpgradeActive:   asBool(false),
					UpgradeRecovery: asBool(true),
					Force:           asBool(false),
				},
			}
			Expect(k8sClient.Create(ctx, nodeOpUpgrade2)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgrade2Name,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying RebootOnSuccess is false when UpgradeActive is false")
			nodeOp2 := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgrade2Name,
				Namespace: "default",
			}, nodeOp2)).To(Succeed())
			Expect(*nodeOp2.Spec.RebootOnSuccess).To(BeFalse())

			By("Cleaning up second test resources")
			Expect(k8sClient.Delete(ctx, nodeOpUpgrade2)).To(Succeed())
			Expect(k8sClient.Delete(ctx, nodeOp2)).To(Succeed())
		})

		It("should set RebootOnSuccess to true when UpgradeActive is true", func() {
			By("Creating NodeOpUpgrade with UpgradeActive=true")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying RebootOnSuccess is true")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())
			Expect(*nodeOp.Spec.RebootOnSuccess).To(BeTrue())
		})

		It("should set RebootOnSuccess to false when UpgradeActive is false", func() {
			By("Creating NodeOpUpgrade with UpgradeActive=false")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(false)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying RebootOnSuccess is false")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())
			Expect(*nodeOp.Spec.RebootOnSuccess).To(BeFalse())
		})

		It("should set RebootOnSuccess to true when upgrading both partitions", func() {
			By("Creating NodeOpUpgrade with both UpgradeActive and UpgradeRecovery true")
			nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
			nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying RebootOnSuccess is true when upgrading both partitions")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())
			Expect(*nodeOp.Spec.RebootOnSuccess).To(BeTrue())
		})

		It("should upgrade master nodes before worker nodes in canary upgrade", func() {
			By("Creating 3 master and 3 worker nodes in random order")
			uniqueSuffix := fmt.Sprintf("-%d", time.Now().UnixNano())
			nodeNames := []string{"master-1", "worker-1", "master-2", "worker-2", "worker-3", "master-3"}
			nodes := make([]*corev1.Node, len(nodeNames))
			for i, name := range nodeNames {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   name + uniqueSuffix,
						Labels: map[string]string{},
					},
				}
				if strings.HasPrefix(name, "master") {
					node.Labels["node-role.kubernetes.io/master"] = labelTrue
				}
				nodes[i] = node
				Expect(k8sClient.Create(ctx, node)).To(Succeed())
				createdNodeNames = append(createdNodeNames, name+uniqueSuffix)
			}

			By("Targeting 2 masters and 2 workers for upgrade")
			targetNodeNames := []string{"master-1", "master-2", "worker-1", "worker-2"}
			targetLabel := "upgrade-test-" + uniqueSuffix
			for _, n := range nodes {
				for _, t := range targetNodeNames {
					if n.Name == t+uniqueSuffix {
						if n.Labels == nil {
							n.Labels = map[string]string{}
						}
						n.Labels[targetLabel] = labelTrue
						Expect(k8sClient.Update(ctx, n)).To(Succeed())
						break // Exit inner loop once we find a match
					}
				}
			}

			for _, targetNodeName := range targetNodeNames {
				node := &corev1.Node{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: targetNodeName + uniqueSuffix}, node)).To(Succeed())
				Expect(node.Labels[targetLabel]).To(Equal(labelTrue))
				// Verify master nodes still have master label
				if strings.HasPrefix(targetNodeName, "master") {
					Expect(node.Labels["node-role.kubernetes.io/master"]).To(Equal(labelTrue))
				}
			}

			nodeOpUpgradeName := fmt.Sprintf("test-master-first-upgrade-%d", time.Now().UnixNano())
			nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
				Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
					Image:           "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
					UpgradeActive:   asBool(false), // Avoid having to complete reboot pods
					UpgradeRecovery: asBool(true),
					Concurrency:     1,
					Force:           asBool(true), // Bypass preflight; this test focuses on NodeOp ordering
					NodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{targetLabel: labelTrue},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			controllerReconciler := &NodeOpUpgradeReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			By("Reconciling to create the NodeOp")
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      nodeOpUpgradeName,
					Namespace: "default",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying NodeOp was created and has correct configuration")
			nodeOp := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      nodeOpUpgradeName,
				Namespace: "default",
			}, nodeOp)).To(Succeed())

			// Verify NodeOp has the correct node selector
			Expect(nodeOp.Spec.NodeSelector).NotTo(BeNil())
			Expect(nodeOp.Spec.NodeSelector.MatchLabels).To(HaveKeyWithValue(targetLabel, labelTrue))
			Expect(nodeOp.Spec.Concurrency).To(Equal(int32(1)))

			By("Reconciling NodeOp to start jobs one-by-one and simulating completions")
			nodeOpReconciler := &NodeOpReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			// Track the order of job creation/completion
			var jobOrder []string
			completedJobs := make([]string, 0, len(targetNodeNames))

			for i := range len(targetNodeNames) {
				By(fmt.Sprintf("Iteration %d: Reconciling NodeOp to create next job", i+1))

				// Reconcile NodeOp to create the next job
				_, err := nodeOpReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Name:      nodeOpUpgradeName,
						Namespace: "default",
					},
				})
				Expect(err).NotTo(HaveOccurred())

				jobList := &batchv1.JobList{}
				err = k8sClient.List(ctx, jobList, client.InNamespace("default"), client.MatchingLabels{
					"kairos.io/nodeop": nodeOpUpgradeName,
				})
				Expect(err).NotTo(HaveOccurred())

				// Find a job that hasn't been completed yet
				var activeJob *batchv1.Job
				for _, job := range jobList.Items {
					jobName := job.Name
					if !contains(completedJobs, jobName) {
						jobCopy := job
						activeJob = &jobCopy
						break
					}
				}

				Expect(activeJob).NotTo(BeNil(), "Should find an active job to complete")

				// Get the node name from the job label and track the order
				if nodeName, exists := activeJob.Labels["kairos.io/node"]; exists {
					jobOrder = append(jobOrder, nodeName)
				}

				// Complete the active job
				Expect(markJobAsCompleted(ctx, k8sClient, activeJob)).To(Succeed())

				// Track this job as completed
				completedJobs = append(completedJobs, activeJob.Name)
				By(fmt.Sprintf("Completed job %s", activeJob.Name))
			}

			// Ensure we processed exactly 4 nodes
			Expect(jobOrder).To(HaveLen(4), "Expected to process exactly 4 nodes")

			By("Verifying that master nodes were upgraded before worker nodes")
			// Fetch fresh node objects from API server to verify labels
			// The first two in jobOrder should be master nodes
			for i := 0; i < 2; i++ {
				name := jobOrder[i]
				node := &corev1.Node{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, node)).To(Succeed())
				_, isMaster := node.Labels["node-role.kubernetes.io/master"]
				Expect(isMaster).To(BeTrue(), fmt.Sprintf("Node %s should be a master", name))
			}
			// The last two should be workers
			for i := 2; i < 4; i++ {
				name := jobOrder[i]
				node := &corev1.Node{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, node)).To(Succeed())
				_, isMaster := node.Labels["node-role.kubernetes.io/master"]
				Expect(isMaster).To(BeFalse(), fmt.Sprintf("Node %s should be a worker", name))
			}
		})

		It("populates Spec.Preflight on the created NodeOp when Spec.Force is false", func() {
			By("Creating the NodeOpUpgrade with Force=false (default)")
			nodeOpUpgrade.Spec.Force = asBool(false)
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the NodeOp has Spec.Preflight set")
			Expect(nodeOp.Spec.Preflight).NotTo(BeNil(),
				"NodeOpUpgrade should populate Spec.Preflight on the NodeOp when Force=false")
			Expect(nodeOp.Spec.Preflight.Command).NotTo(BeEmpty())

			By("Verifying the preflight Command is a shell invocation that uses /dev/termination-log to report skip")
			Expect(nodeOp.Spec.Preflight.Command).To(HaveLen(3))
			Expect(nodeOp.Spec.Preflight.Command[0]).To(Equal("/bin/sh"))
			Expect(nodeOp.Spec.Preflight.Command[1]).To(Equal("-c"))
			Expect(nodeOp.Spec.Preflight.Command[2]).To(ContainSubstring("TERMINATION_LOG"),
				"the script must communicate skip via the TERMINATION_LOG path (defaults to /dev/termination-log)")

			By("Verifying Spec.Preflight.Image is empty so it defaults to Spec.Image at the NodeOp level")
			Expect(nodeOp.Spec.Preflight.Image).To(BeEmpty())

			By("Verifying Spec.Preflight.ActiveDeadlineSeconds is set")
			Expect(nodeOp.Spec.Preflight.ActiveDeadlineSeconds).NotTo(BeNil())
			Expect(*nodeOp.Spec.Preflight.ActiveDeadlineSeconds).To(BeNumerically(">", 0))
		})

		Context("spec.resources", func() {
			nodeUpgradeResources := func() *corev1.ResourceRequirements {
				return &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("250m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				}
			}

			It("leaves the created NodeOp's Resources nil when unset", func() {
				By("Creating the NodeOpUpgrade without Resources")
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				By("Reconciling the created NodeOpUpgrade")
				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying the NodeOp's Resources are nil")
				Expect(nodeOp.Spec.Resources).To(BeNil())
				Expect(nodeOp.Spec.PreflightResources).To(BeNil())
				Expect(nodeOp.Spec.RebootResources).To(BeNil())
			})

			It("passes resources to the created NodeOp", func() {
				By("Creating the NodeOpUpgrade with Resources set")
				reqs := nodeUpgradeResources()
				preflightReqs := &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
				}
				rebootReqs := &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				}
				nodeOpUpgrade.Spec.Resources = reqs
				nodeOpUpgrade.Spec.PreflightResources = preflightReqs
				nodeOpUpgrade.Spec.RebootResources = rebootReqs
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				By("Reading the NodeOpUpgrade back through the API server")
				nodeUpgr := &kairosiov1alpha1.NodeOpUpgrade{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeOpUpgradeName, Namespace: "default"}, nodeUpgr)).To(Succeed())
				Expect(nodeUpgr.Spec.Resources).NotTo(BeNil())
				Expect(*nodeUpgr.Spec.Resources).To(Equal(*reqs))
				Expect(nodeUpgr.Spec.PreflightResources).NotTo(BeNil())
				Expect(*nodeUpgr.Spec.PreflightResources).To(Equal(*preflightReqs))
				Expect(nodeUpgr.Spec.RebootResources).NotTo(BeNil())
				Expect(*nodeUpgr.Spec.RebootResources).To(Equal(*rebootReqs))

				By("Reconciling the created NodeOpUpgrade")
				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying the NodeOp carries the same Resources")
				Expect(nodeOp.Spec.Resources).NotTo(BeNil())
				Expect(*nodeOp.Spec.Resources).To(Equal(*reqs))
				Expect(nodeOp.Spec.PreflightResources).NotTo(BeNil())
				Expect(*nodeOp.Spec.PreflightResources).To(Equal(*preflightReqs))
				Expect(nodeOp.Spec.RebootResources).NotTo(BeNil())
				Expect(*nodeOp.Spec.RebootResources).To(Equal(*rebootReqs))
			})
		})

		It("leaves Spec.Preflight nil on the created NodeOp when Spec.Force is true", func() {
			By("Creating the NodeOpUpgrade with Force=true")
			nodeOpUpgrade.Spec.Force = asBool(true)
			Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

			By("Reconciling")
			nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying Spec.Preflight is nil so the upgrade runs everywhere with no preflight check")
			Expect(nodeOp.Spec.Preflight).To(BeNil())
		})

		Context("--exclude-path propagation", func() {
			// Spec.ExcludePaths is passed through as is, after the
			// automatic exclusions the script works out at run time (see
			// the "generateUpgradeCommand upgrade source" tests). These tests
			// check the generated script text, so only the user's paths
			// appear here as literal --exclude-path flags.

			const activeSource = "--source \"dir:${UPGRADE_ROOTFS}\""
			const recoverySource = "--recovery --source \"dir:${UPGRADE_ROOTFS}\""

			upgradeLine := func(script, sourceFlag string) string {
				needle := "kairos-agent upgrade " + sourceFlag
				idx := strings.Index(script, needle)
				Expect(idx).To(BeNumerically(">=", 0), "expected to find %q in script", needle)
				line := script[idx:]
				if nl := strings.IndexByte(line, '\n'); nl >= 0 {
					line = line[:nl]
				}
				return line
			}

			expectExcludesAfter := func(script, sourceFlag string, expectedPaths []string) {
				line := upgradeLine(script, sourceFlag)
				for _, p := range expectedPaths {
					Expect(line).To(ContainSubstring("--exclude-path '"+p+"'"),
						"line was: %s", line)
				}
			}

			It("emits no literal --exclude-path when ExcludePaths is unset", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
				nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				Expect(upgradeLine(nodeOp.Spec.Command[2], activeSource)).NotTo(ContainSubstring("--exclude-path"))
			})

			It("emits no literal --exclude-path when ExcludePaths is explicitly empty", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
				nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
				nodeOpUpgrade.Spec.ExcludePaths = []string{}
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				Expect(upgradeLine(nodeOp.Spec.Command[2], activeSource)).NotTo(ContainSubstring("--exclude-path"))
			})

			It("emits user-configured ExcludePaths in order", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
				nodeOpUpgrade.Spec.UpgradeRecovery = asBool(false)
				nodeOpUpgrade.Spec.ExcludePaths = []string{"/var/lib/mystuff", "/opt/keep"}
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				Expect(upgradeLine(nodeOp.Spec.Command[2], activeSource)).To(HaveSuffix(
					" --exclude-path '/var/lib/mystuff' --exclude-path '/opt/keep'"))
			})

			It("emits excludes on the recovery-only invocation", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(false)
				nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
				nodeOpUpgrade.Spec.ExcludePaths = []string{"/var/lib/mystuff"}
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				expectExcludesAfter(nodeOp.Spec.Command[2], recoverySource, []string{"/var/lib/mystuff"})
			})

			It("emits excludes on both invocations when upgrading both partitions", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
				nodeOpUpgrade.Spec.UpgradeRecovery = asBool(true)
				nodeOpUpgrade.Spec.ExcludePaths = []string{"/var/lib/mystuff"}
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				script := nodeOp.Spec.Command[2]
				expectExcludesAfter(script, recoverySource, []string{"/var/lib/mystuff"})
				expectExcludesAfter(script, activeSource, []string{"/var/lib/mystuff"})
			})

			It("wraps each path in single quotes so shell metacharacters are literal", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
				nodeOpUpgrade.Spec.ExcludePaths = []string{"/tmp/with space/keep"}
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				Expect(nodeOp.Spec.Command[2]).To(ContainSubstring(
					"--exclude-path '/tmp/with space/keep'",
				))
			})

			It("escapes embedded single quotes with the '\\'' pattern", func() {
				nodeOpUpgrade.Spec.UpgradeActive = asBool(true)
				nodeOpUpgrade.Spec.ExcludePaths = []string{"/tmp/it's/keep"}
				Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())

				nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, nodeOpUpgradeName)
				Expect(err).NotTo(HaveOccurred())

				Expect(nodeOp.Spec.Command[2]).To(ContainSubstring(
					`--exclude-path '/tmp/it'\''s/keep'`,
				))
			})
		})
	})
})

var _ = Describe("NodeOpUpgrade with an empty image", func() {
	It("is rejected by the API server", func() {
		nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("empty-image-%d", time.Now().UnixNano()),
				Namespace: "default",
			},
			Spec: kairosiov1alpha1.NodeOpUpgradeSpec{Image: ""},
		}

		err := k8sClient.Create(context.Background(), nodeOpUpgrade)
		if err == nil {
			_ = k8sClient.Delete(context.Background(), nodeOpUpgrade)
		}
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring("spec.image"))
	})

	It("does not create a NodeOp for an object stored before the image was validated", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "stored-empty-image", Namespace: "default"}
		nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       kairosiov1alpha1.NodeOpUpgradeSpec{Image: ""},
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(nodeOpUpgrade).
			WithStatusSubresource(nodeOpUpgrade).
			Build()
		r := &NodeOpUpgradeReconciler{Client: c, Scheme: scheme.Scheme}

		for range 2 {
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}), "an empty image must not be requeued")
		}

		nodeOps := &kairosiov1alpha1.NodeOpList{}
		Expect(c.List(ctx, nodeOps, client.InNamespace("default"))).To(Succeed())
		Expect(nodeOps.Items).To(BeEmpty())

		updated := &kairosiov1alpha1.NodeOpUpgrade{}
		Expect(c.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(phaseFailed))
		Expect(updated.Status.Message).To(ContainSubstring("spec.image"))
		Expect(updated.Status.NodeOpName).To(BeEmpty())

		By("creating the NodeOp once the image is set")
		updated.Spec.Image = "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1"
		Expect(c.Update(ctx, updated)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		nodeOp := &kairosiov1alpha1.NodeOp{}
		Expect(c.Get(ctx, key, nodeOp)).To(Succeed())
		Expect(nodeOp.Spec.Image).To(Equal(updated.Spec.Image))
	})
})

// Helper for string slice contains
func contains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

var _ = Describe("NodeOpUpgrade with neither partition requested", func() {
	var (
		ctx  context.Context
		name string
	)

	BeforeEach(func() {
		ctx = context.Background()
		name = fmt.Sprintf("test-nothing-to-upgrade-%d", time.Now().UnixNano())
	})

	// upgradeRecovery defaults to false, so `upgradeActive: false` on its own
	// lands here. The branch chain in generateUpgradeCommand used to read that
	// as "neither specified" and upgrade the active partition anyway, with
	// RebootOnSuccess false because it comes from the same flag.
	It("creates no NodeOp and says why", func() {
		nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
				Image:         "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
				UpgradeActive: asBool(false),
			},
		}
		Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeOpUpgrade))).To(Succeed())
		})

		_, err := reconcileNodeOpUpgrade(ctx, k8sClient, name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no NodeOp must be created")

		updated := &kairosiov1alpha1.NodeOpUpgrade{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(phaseFailed))
		Expect(updated.Status.Message).To(Equal(nothingToUpgradeMessage))
		Expect(updated.Status.NodeOpName).To(BeEmpty())
	})

	It("starts the upgrade once the recovery partition is asked for", func() {
		nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: kairosiov1alpha1.NodeOpUpgradeSpec{
				Image:           "quay.io/kairos/opensuse:leap-15.6-standard-amd64-generic-v3.4.2-k3sv1.30.11-k3s1",
				UpgradeActive:   asBool(false),
				UpgradeRecovery: asBool(true),
			},
		}
		Expect(k8sClient.Create(ctx, nodeOpUpgrade)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeOpUpgrade))).To(Succeed())
		})

		nodeOp, err := reconcileNodeOpUpgrade(ctx, k8sClient, name)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeOp))).To(Succeed())
		})
		Expect(nodeOp.Spec.Command[2]).To(ContainSubstring("upgrade --recovery --source \"dir:${UPGRADE_ROOTFS}\""))
	})
})
