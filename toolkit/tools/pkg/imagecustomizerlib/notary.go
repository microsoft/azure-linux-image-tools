// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/notaryproject/notation-go"
	"github.com/notaryproject/notation-go/dir"
	"github.com/notaryproject/notation-go/registry"
	"github.com/notaryproject/notation-go/verifier"
	"github.com/notaryproject/notation-go/verifier/trustpolicy"
	"github.com/notaryproject/notation-go/verifier/truststore"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	orasregistry "oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
)

const (
	// The maximum number of singatures an OCI artifact is expected to have.
	// This is mostly just a denial-of-service protection limit.
	// So, the number is set to be unrealistically large.
	maxOciSignatures = 50
)

type ociSignatureCheckOptions struct {
	CertificatesFs       fs.FS
	CACertificateFsPath  string
	TSACertificateFsPath string
}

// checkNotationSignature verifies the Notation signature of an OCI artifact.
// buildDir must exist and be a writable directory, as it is used to create a temporary trust store.
func checkNotationSignature(ctx context.Context, buildDir string, remoteRepo *remote.Repository,
	descriptor ociv1.Descriptor, options ociSignatureCheckOptions,
) error {
	// Recreate the full artifact reference URI for the provided digest.
	digestUri := createOciDigestUri(remoteRepo.Reference, descriptor)
	logger.Log.Debugf("Verifying OCI signature (%s)", digestUri)

	trustStorePath, err := os.MkdirTemp(buildDir, "trust-store-path-")
	if err != nil {
		return fmt.Errorf("failed to create OCI signature check certificate store:\n%w", err)
	}
	defer os.RemoveAll(trustStorePath)

	verifier, err := createNotationX509Verifier(trustStorePath, options)
	if err != nil {
		return err
	}

	verifyOptions := notation.VerifyOptions{
		ArtifactReference:    digestUri,
		MaxSignatureAttempts: maxOciSignatures,
	}

	notaryRepo := registry.NewRepository(remoteRepo)

	// Verify signature.
	_, _, err = notation.Verify(ctx, verifier, notaryRepo, verifyOptions)
	if err != nil {
		return err
	}

	return nil
}

// Create the full digest URI of an OCI artifact.
func createOciDigestUri(registry orasregistry.Reference, artifact ociv1.Descriptor) string {
	reference := registry
	reference.Reference = artifact.Digest.String()
	digestUri := reference.String()
	return digestUri
}

// Add a certificate to a notation trust store.
// This is mostly just a directory that contains the public certificates. Though Notation has a specific directory
// layout that you have to follow.
func addNotationX509TrustStoreCert(trustStoreFs dir.SysFS, trustStoreName string, trustStoreType truststore.Type,
	certificateFs fs.FS, certificateFsPath string,
) error {
	certDestinationDir, err := trustStoreFs.SysPath(dir.X509TrustStoreDir(string(trustStoreType), trustStoreName))
	if err != nil {
		return err
	}

	certDestinationPath := filepath.Join(certDestinationDir, filepath.Base(certificateFsPath))

	// Copy certificate into trust store.
	err = file.CopyResourceFile(certificateFs, certificateFsPath, certDestinationPath, os.ModePerm, os.ModePerm)
	if err != nil {
		return fmt.Errorf("failed to create OCI signature check certificate file (%s):\n%w", certDestinationPath,
			err)
	}

	return nil
}

// Create a Notation verifier from an x509 trust store.
func createNotationX509Verifier(trustStorePath string, options ociSignatureCheckOptions,
) (notation.Verifier, error) {
	trustPolicyName := "trust-policy"
	trustStoreName := "trust-store"

	// Create a directory to use as a trust store.
	trustStoreFs := dir.NewSysFS(trustStorePath)

	// Add CA cert.
	err := addNotationX509TrustStoreCert(trustStoreFs, trustStoreName, truststore.TypeCA, options.CertificatesFs,
		options.CACertificateFsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to add CA cert to trust store:\n%w", err)
	}

	// Add TSA (Timestamp authority) cert.
	err = addNotationX509TrustStoreCert(trustStoreFs, trustStoreName, truststore.TypeTSA, options.CertificatesFs,
		options.TSACertificateFsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to add TSA cert to trust store:\n%w", err)
	}

	// Create Notation trust store.
	trustStore := truststore.NewX509TrustStore(trustStoreFs)

	trustPolicy := &trustpolicy.Document{
		Version: "1.0",
		TrustPolicies: []trustpolicy.TrustPolicy{
			{
				Name: trustPolicyName,
				RegistryScopes: []string{
					// Appply policy to all OCI artifacts.
					"*",
				},
				SignatureVerification: trustpolicy.SignatureVerification{
					VerificationLevel: "strict",
				},
				TrustStores: []string{
					// The sub trust-stores to use in this policy.
					string(truststore.TypeCA) + ":" + trustStoreName,
					string(truststore.TypeTSA) + ":" + trustStoreName,
				},
				TrustedIdentities: []string{
					// The identities that are permitted in the sub trust-stores.
					"*",
				},
			},
		},
	}

	// Create verifier.
	verifierOptions := verifier.VerifierOptions{}

	verifier, err := verifier.NewWithOptions(trustPolicy, trustStore, nil, verifierOptions)
	if err != nil {
		return nil, err
	}

	return verifier, nil
}
