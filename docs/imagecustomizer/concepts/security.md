---
parent: Concepts
nav_order: 5
---

# Security

Image Customizer does not provide any security guarantees. If you need to run it on
untrusted input, then you must use a security sandbox, such as a virtual machine.

Image Customizer assumes that all inputs are trusted, including but not limited to:

- The config file
  - For example, the configuration file can contain custom
    [scripts](../api/configuration/script.md) that can do anything.
- The base image
  - For example, the base image may contain a malicious version of tooling used by
    Image Customizer (e.g. `dnf`).
- Package (e.g. RPM) sources
  - For example, a package can contain post-installation scripts that can do anything.

It is not considered a security vulnerability if malicious inputs that Image Customizer
assumes to be trusted can compromise the build host.

## Cryptographic signature validation

Image Customizer performs cryptographic signature validation in two cases:

- Verifying the [Notation](https://github.com/notaryproject/notation) signature of
  [Azure Linux OCI base images](../api/configuration/azurelinuximage.md) stored in the
  [Microsoft Artifact Registry](https://mcr.microsoft.com).
- Verifying package signatures or repository metadata through the distribution's package
  manager, when signature verification is enabled.

Before signature validation, these inputs are considered untrusted. Incorrect handling
of artifacts before signature validation may be considered a security vulnerability.

However, signature verification only verifies the publisher of the artifact. It does not
guarantee that the artifact is safe.

## OS configuration

Image Customizer has some APIs that assist with configuring security-sensitive OS
features (e.g. [SELinux](../api/configuration/selinux.md),
[dm-verity](../api/configuration/verity.md), etc.).

If Image Customizer misconfigures these features (in a way not intended by the user),
then this may be considered a security vulnerability.
