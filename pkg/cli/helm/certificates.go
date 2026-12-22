/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package helm

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/spf13/pflag"
	helm "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

// CertificateOptions selects a dedicated signing CA without passing private material through Helm.
type CertificateOptions struct {
	CACert        string
	CAKey         string
	CASecret      string
	CertIssuer    string
	CABundle      string
	RotationPhase string
	RotateCA      bool
	// caBundlePEM replays a recorded public bundle in place of the --ca-bundle file.
	caBundlePEM []byte
}

// AddFlags registers the certificate options shared by install and upgrade.
func (o *CertificateOptions) AddFlags(flags *pflag.FlagSet) {
	flags.StringVar(&o.CACert, "ca-cert", "", "Path to a dedicated signing CA PEM (requires --ca-key; private material is never stored in Helm)")
	flags.StringVar(&o.CAKey, "ca-key", "", "Path to the signing CA private key (requires --ca-cert; imports a retained, create-only Kubernetes Secret)")
	flags.StringVar(&o.CASecret, "ca-secret", "", "Existing operator-owned TLS signing Secret in radius-system; never adopted or overwritten")
	flags.StringVar(&o.CertIssuer, "cert-issuer", "", "Existing cert-manager.io Issuer/name or ClusterIssuer/name; requires dedicated public --ca-bundle on fresh install; connected checks establish issuer readiness only")
	flags.StringVar(&o.CABundle, "ca-bundle", "", "Path to exactly one public dedicated signing CA PEM for --cert-issuer; never a private key or parent chain")
	flags.StringVar(&o.RotationPhase, "ca-rotation-phase", "", "CA rotation phase: publish, adopt, issue, retire, or recover (before issuance only; forward-only afterwards); each barrier waits for observed loaded trust")
	flags.BoolVar(&o.RotateCA, "rotate-ca", false, "Replace both Radius-owned CAs (aggregation only with external TLS); internal CA changes stay blocked until every component, including the deployment engine, reports its loaded trust")
}

// Validate checks flag combinations before contacting the cluster.
func (o CertificateOptions) Validate() error {
	if o.RotateCA && (o.RotationPhase != "" || o.Specified()) {
		return errors.New("--rotate-ca cannot be combined with a phase or a supplied CA; use certificate selection flags for a BYO CA transition")
	}
	if o.RotationPhase != "" && o.RotationPhase != "publish" && o.RotationPhase != "adopt" &&
		o.RotationPhase != "issue" && o.RotationPhase != "retire" && o.RotationPhase != "recover" {
		return fmt.Errorf("unrecognized --ca-rotation-phase; this CLI cannot rotate or recover a CA")
	}
	if o.RotationPhase != "" && o.RotationPhase != "publish" && o.RotationPhase != "recover" && o.Specified() {
		return fmt.Errorf("cannot select a target CA during the %s phase", o.RotationPhase)
	}
	if (o.CACert == "") != (o.CAKey == "") {
		return fmt.Errorf("--ca-cert and --ca-key must be supplied together")
	}
	count := 0
	for _, present := range []bool{o.CACert != "", o.CASecret != "", o.CertIssuer != ""} {
		if present {
			count++
		}
	}
	if count > 1 {
		return fmt.Errorf("--ca-cert/--ca-key, --ca-secret and --cert-issuer are mutually exclusive")
	}
	if o.CABundle != "" && o.CertIssuer == "" {
		return fmt.Errorf("--ca-bundle requires --cert-issuer")
	}
	if o.CertIssuer != "" {
		if _, err := parseCertificateIssuer(o.CertIssuer); err != nil {
			return err
		}
	}
	if o.CASecret != "" {
		return validateCASecretName(o.CASecret)
	}
	return nil
}

// ValidateFlags also rejects explicitly empty certificate flags rather than treating them as omitted.
func (o CertificateOptions) ValidateFlags(flags *pflag.FlagSet) error {
	for _, name := range []string{"ca-cert", "ca-key", "ca-secret", "cert-issuer", "ca-bundle", "ca-rotation-phase"} {
		flag := flags.Lookup(name)
		if flag != nil && flag.Changed && flag.Value.String() == "" {
			return fmt.Errorf("--%s must not be empty", name)
		}
	}
	return o.Validate()
}

// Specified reports whether certificate selection was requested.
func (o CertificateOptions) Specified() bool {
	return o.CACert != "" || o.CAKey != "" || o.CASecret != "" || o.CertIssuer != "" || o.CABundle != ""
}

type certificateIssuerReference struct {
	Group string
	Kind  string
	Name  string
}

func parseCertificateIssuer(value string) (certificateIssuerReference, error) {
	kind, name, found := strings.Cut(value, "/")
	if !found || (kind != "Issuer" && kind != "ClusterIssuer") || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return certificateIssuerReference{}, fmt.Errorf("--cert-issuer must be Issuer/name or ClusterIssuer/name with a valid Kubernetes name; group is cert-manager.io")
	}
	return certificateIssuerReference{Group: "cert-manager.io", Kind: kind, Name: name}, nil
}

func validateCASecretName(name string) error {
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return fmt.Errorf("CA Secret must have a valid Kubernetes Secret name")
	}
	switch name {
	case "radius-ca", "radius-apiserver-ca", "radius-apiserver-trust", "ucp-cert", "ucp-apiserver-tls", "ucp-spiffe", "applications-rp-spiffe", "dynamic-rp-spiffe", "bicep-de-spiffe":
		return fmt.Errorf("CA Secret must not name a Radius-managed certificate Secret")
	}
	return nil
}

// validateSigningCA accepts a signing CA followed by an optional, ordered issuance parent chain.
// Only the first certificate becomes Radius trust, never the organization root or returned leaf ca.crt.
func validateSigningCA(certPEM, keyPEM []byte, now time.Time) (*x509.Certificate, error) {
	return validateSigningCAAt(certPEM, keyPEM, &now)
}

// validateSigningCAAt skips only the validity window when now is nil.
func validateSigningCAAt(certPEM, keyPEM []byte, now *time.Time) (*x509.Certificate, error) {
	certs, err := parseSigningCertificatesAt(certPEM, now)
	if err != nil {
		return nil, err
	}
	keyBlock, rest := pem.Decode(bytes.TrimSpace(keyPEM))
	if keyBlock == nil || len(bytes.TrimSpace(rest)) != 0 || len(keyBlock.Headers) != 0 ||
		bytes.Count(keyPEM, []byte("-----BEGIN ")) != 1 ||
		!bytes.HasPrefix(bytes.TrimSpace(keyPEM), []byte("-----BEGIN "+keyBlock.Type+"-----")) {
		return nil, fmt.Errorf("CA key must contain exactly one unencrypted PEM private key")
	}
	if _, err := tls.X509KeyPair(bytes.TrimSpace(certPEM), bytes.TrimSpace(keyPEM)); err != nil {
		// Parser errors can contain input-derived data. Never forward them for signing material.
		return nil, fmt.Errorf("CA key must be a supported unencrypted private key matching the first CA certificate")
	}
	return certs[0], nil
}

// chartContainsPrivateKey reports whether a file or value loaded with the chart or its dependencies holds key.
// Helm stores loaded chart files and values in release history; matching the parsed key catches copies, symlinks
// and re-encoded keys regardless of path.
func chartContainsPrivateKey(selected *chart.Chart, key crypto.PrivateKey) bool {
	for _, files := range [][]*common.File{selected.Raw, selected.Files, selected.Templates} {
		if slices.ContainsFunc(files, func(file *common.File) bool { return dataContainsPrivateKey(file.Data, key) }) {
			return true
		}
	}
	return valueContainsPrivateKey(selected.Values, key) ||
		slices.ContainsFunc(selected.Dependencies(), func(dependency *chart.Chart) bool { return chartContainsPrivateKey(dependency, key) })
}

// valueContainsPrivateKey reports whether a decoded chart value, or the base64 decoding of a string value, holds key.
func valueContainsPrivateKey(value any, key crypto.PrivateKey) bool {
	switch v := value.(type) {
	case map[string]any:
		for _, item := range v {
			if valueContainsPrivateKey(item, key) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, func(item any) bool { return valueContainsPrivateKey(item, key) })
	case string:
		decoded, err := base64.StdEncoding.DecodeString(v)
		return dataContainsPrivateKey([]byte(v), key) || err == nil && dataContainsPrivateKey(decoded, key)
	}
	return false
}

// dataContainsPrivateKey reports whether data is key as DER or holds it as PEM in any supported encoding, including
// indented PEM such as a YAML block scalar.
func dataContainsPrivateKey(data []byte, key crypto.PrivateKey) bool {
	matches := func(der []byte) bool {
		candidate, err := parsePrivateKeyDER(der)
		equal, ok := candidate.(interface{ Equal(crypto.PrivateKey) bool })
		return err == nil && ok && equal.Equal(key)
	}
	if matches(data) {
		return true
	}
	lines := bytes.Split(data, []byte("\n"))
	for i := range lines {
		lines[i] = bytes.TrimLeft(lines[i], " \t")
	}
	for block, rest := pem.Decode(bytes.Join(lines, []byte("\n"))); block != nil; block, rest = pem.Decode(rest) {
		if matches(block.Bytes) {
			return true
		}
	}
	return false
}

// parsePrivateKeyDER parses the unencrypted private key encodings accepted for --ca-key: PKCS#8, PKCS#1 and SEC1.
func parsePrivateKeyDER(der []byte) (crypto.PrivateKey, error) {
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		return key, nil
	}
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	return x509.ParseECPrivateKey(der)
}

func validatePublicCA(certPEM []byte, now time.Time) (*x509.Certificate, error) {
	return validatePublicCAAt(certPEM, &now)
}

// validatePublicCAAt skips only the validity window when now is nil.
func validatePublicCAAt(certPEM []byte, now *time.Time) (*x509.Certificate, error) {
	public, err := parseCertificateBundlePEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("CA certificate must contain only PEM certificates: %w", err)
	}
	if len(public) != 1 {
		return nil, fmt.Errorf("CA trust bundle must contain exactly one dedicated signing CA certificate, without its parent chain")
	}
	certs, err := parseSigningCertificatesAt(certPEM, now)
	if err != nil {
		return nil, err
	}
	return certs[0], nil
}

func parseSigningCertificates(certPEM []byte, now time.Time) ([]*x509.Certificate, error) {
	return parseSigningCertificatesAt(certPEM, &now)
}

// parseSigningCertificatesAt makes every check except the validity window when now is nil.
func parseSigningCertificatesAt(certPEM []byte, now *time.Time) ([]*x509.Certificate, error) {
	certs, err := parseCertificateBundlePEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("CA certificate must contain only PEM certificates without malformed PEM: %w", err)
	}
	seen := map[string]bool{}
	for _, cert := range certs {
		if seen[string(cert.Raw)] {
			return nil, fmt.Errorf("CA certificate chain contains a duplicate certificate")
		}
		seen[string(cert.Raw)] = true
		if !cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil, fmt.Errorf("CA certificate requires CA basic constraints and certificate signing key usage")
		}
		if now != nil && (now.Before(cert.NotBefore) || !now.Before(cert.NotAfter)) {
			return nil, fmt.Errorf("CA certificate is not currently valid")
		}
		switch key := cert.PublicKey.(type) {
		case *ecdsa.PublicKey:
			if key.Curve != elliptic.P256() && key.Curve != elliptic.P384() {
				return nil, fmt.Errorf("CA ECDSA key must use P-256 or P-384")
			}
		case *rsa.PublicKey:
			if key.N.BitLen() < 2048 {
				return nil, fmt.Errorf("CA RSA key must be at least 2048 bits")
			}
		default:
			return nil, fmt.Errorf("CA key must use ECDSA P-256/P-384 or RSA with at least 2048 bits")
		}
		if len(cert.UnhandledCriticalExtensions) > 0 {
			return nil, fmt.Errorf("CA certificate has unsupported critical extensions")
		}
	}
	for index := 1; index < len(certs); index++ {
		if !bytes.Equal(certs[index-1].RawIssuer, certs[index].RawSubject) {
			return nil, fmt.Errorf("CA certificate chain must contain the signing CA followed by its issuance parents")
		}
		if err := certs[index-1].CheckSignatureFrom(certs[index]); err != nil {
			return nil, fmt.Errorf("CA certificate chain must contain the signing CA followed by its issuance parents")
		}
		// CheckSignatureFrom does not enforce the parent's path length.
		if certs[index].MaxPathLenZero || (certs[index].MaxPathLen > 0 && index > certs[index].MaxPathLen) {
			return nil, fmt.Errorf("CA certificate chain exceeds a parent's path length constraint")
		}
	}
	last := certs[len(certs)-1]
	if bytes.Equal(last.RawIssuer, last.RawSubject) {
		if err := last.CheckSignatureFrom(last); err != nil {
			return nil, fmt.Errorf("self-signed CA certificate has an invalid or unsupported signature")
		}
	}
	return certs, nil
}

type certificatePlan struct {
	client        kubernetes.Interface
	namespace     string
	secret        *corev1.Secret
	beforeWrite   func(context.Context) error
	requiresLease bool
	signingSecret *corev1.Secret
	chain         []*x509.Certificate
	recheck       func() error
}

func (i *Impl) certificateClient(kubeContext string) (kubernetes.Interface, error) {
	if i.newCertificateClient != nil {
		return i.newCertificateClient(kubeContext)
	}
	config, err := clikubernetes.NewCLIClientConfig(kubeContext)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(config)
}

func certificateValues(values map[string]any) map[string]any {
	global, _ := values["global"].(map[string]any)
	rbac, _ := global["rbac"].(map[string]any)
	certificates, _ := rbac["certificates"].(map[string]any)
	return certificates
}

func certificateMode(values map[string]any) string {
	mode, ok := certificateValues(values)["mode"]
	if !ok {
		return "selfSigned"
	}
	text, _ := mode.(string)
	return text
}

func validateCertificateSettings(values map[string]any) error {
	global, _ := values["global"].(map[string]any)
	rbac, _ := global["rbac"].(map[string]any)
	if raw, exists := rbac["certificates"]; exists && raw != nil {
		if _, ok := raw.(map[string]any); !ok {
			return fmt.Errorf("global.rbac.certificates must be a mapping")
		}
	}
	return nil
}

func setCertificateValues(values map[string]any, certificates map[string]any) {
	global, ok := values["global"].(map[string]any)
	if !ok {
		global = map[string]any{}
		values["global"] = global
	}
	rbac, ok := global["rbac"].(map[string]any)
	if !ok {
		rbac = map[string]any{}
		global["rbac"] = rbac
	}
	rbac["certificates"] = certificates
}

func unchangedCertificateSelection(stored, current map[string]any) error {
	if err := unchangedCertificateReference(stored, current); err != nil {
		return err
	}
	if certificateMode(current) == "selfSigned" {
		return nil
	}
	ca, err := validatePublicCA([]byte(stringValue(certificateValues(current)["caBundle"])), time.Now())
	if err != nil {
		return err
	}
	if !sameCACertificate(stringValue(certificateValues(stored)["caBundle"]), ca) {
		return fmt.Errorf("changing or recovering CA trust requires coordinated CA migration; preserve the stored dedicated CA")
	}
	return nil
}

func unchangedCertificateReference(stored, current map[string]any) error {
	if certificateMode(stored) != certificateMode(current) {
		return fmt.Errorf("certificate mode changes require coordinated CA migration; keep the installed mode")
	}
	switch certificateMode(current) {
	case "caSecret":
		if certificateValues(stored)["caSecret"] != certificateValues(current)["caSecret"] {
			return fmt.Errorf("changing the signing Secret requires coordinated CA migration")
		}
	case "issuerRef":
		oldIssuer, err := issuerReference(certificateValues(stored))
		if err != nil {
			return fmt.Errorf("stored issuer reference is invalid; recover its pinned settings before upgrading: %w", err)
		}
		newIssuer, err := issuerReference(certificateValues(current))
		if err != nil {
			return err
		}
		if oldIssuer != newIssuer {
			return fmt.Errorf("changing the certificate issuer requires coordinated CA migration")
		}
	}
	return nil
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

// prepareCertificateSelection validates the desired selection without authorizing a transition.
func (i *Impl) prepareCertificateSelection(ctx context.Context, options ClusterOptions, selected *chart.Chart, current map[string]any, kubeContext string, deployed map[string]any) (*certificatePlan, error) {
	defaults := selected.Values
	o := options.Certificates
	if err := o.Validate(); err != nil {
		return nil, err
	}
	stored := options.RadiusReleaseValues
	for _, values := range []map[string]any{defaults, current, stored} {
		if err := validateCertificateSettings(values); err != nil {
			return nil, err
		}
	}
	if options.ResetValues && len(certificateValues(stored)) > 0 {
		return nil, fmt.Errorf("--reset-values cannot discard stored certificate settings; omit it to preserve the signing CA and trust, or use coordinated CA migration")
	}
	if options.ResetValues {
		stored = nil
	}
	merged := resolveEffectiveChartValues(defaults, stored, current)
	if selfSignedOnly(defaults) {
		if o.Specified() || !selfSignedOnly(merged) || (certificateValues(defaults) == nil && len(certificateValues(merged)) != 0) {
			return nil, fmt.Errorf("selected Radius chart does not support certificate selection")
		}
	}
	if certificateValues(current)["mode"] == "selfSigned" && certificateMode(stored) != "selfSigned" {
		settings := copyValues(certificateValues(merged))
		for _, field := range []string{"caSecret", "caBundle"} {
			if _, explicit := certificateValues(current)[field]; !explicit {
				settings[field] = ""
			}
		}
		if _, explicit := certificateValues(current)["issuerRef"]; !explicit {
			settings["issuerRef"] = map[string]any{"group": "cert-manager.io", "kind": "Issuer", "name": ""}
		}
		setCertificateValues(merged, settings)
		setCertificateValues(current, copyValues(settings))
	}
	var certPEM, keyPEM []byte
	var signingCA *x509.Certificate
	secretName := o.CASecret
	if o.Specified() {
		selection := copyValues(certificateValues(current))
		if len(selection) != 0 {
			return nil, fmt.Errorf("certificate flags cannot be combined with global.rbac.certificates overrides")
		}
	}
	if o.CACert != "" || secretName != "" {
		if o.CACert != "" {
			var err error
			certPEM, err = os.ReadFile(o.CACert)
			if err != nil {
				return nil, fmt.Errorf("cannot read --ca-cert file")
			}
			keyPEM, err = os.ReadFile(o.CAKey)
			if err != nil {
				return nil, fmt.Errorf("cannot read --ca-key file")
			}
			signingCA, err = validateSigningCA(certPEM, keyPEM, time.Now())
			if err != nil {
				return nil, err
			}
			block, _ := pem.Decode(bytes.TrimSpace(keyPEM))
			key, err := parsePrivateKeyDER(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("CA key must be a supported unencrypted private key matching the first CA certificate")
			}
			if chartContainsPrivateKey(selected, key) {
				return nil, fmt.Errorf("selected Radius chart contains the --ca-key private key, which Helm would store in release history; move the key outside the chart directory or exclude it with .helmignore")
			}
			fingerprint := sha256.Sum256(signingCA.Raw)
			secretName = fmt.Sprintf("radius-imported-ca-%x", fingerprint[:16])
		}
		setCertificateValues(merged, map[string]any{"mode": "caSecret", "caSecret": secretName})
	}
	if o.CertIssuer != "" {
		issuer, err := parseCertificateIssuer(o.CertIssuer)
		if err != nil {
			return nil, err
		}
		settings := copyValues(certificateValues(merged))
		settings["mode"] = "issuerRef"
		delete(settings, "caSecret")
		settings["issuerRef"] = map[string]any{"group": issuer.Group, "kind": issuer.Kind, "name": issuer.Name}
		if o.caBundlePEM != nil {
			settings["caBundle"] = string(o.caBundlePEM)
		} else if o.CABundle != "" {
			publicPEM, err := os.ReadFile(o.CABundle)
			if err != nil {
				return nil, fmt.Errorf("cannot read --ca-bundle file")
			}
			settings["caBundle"] = string(publicPEM)
		} else if !options.RadiusInstalled && options.RadiusReleaseValues == nil {
			return nil, fmt.Errorf("--cert-issuer requires --ca-bundle for a fresh installation")
		}
		setCertificateValues(merged, settings)
	}
	mode := certificateMode(merged)
	if mode != "selfSigned" && mode != "caSecret" && mode != "issuerRef" {
		return nil, fmt.Errorf("unsupported certificate mode; use selfSigned, caSecret or issuerRef")
	}
	settings := certificateValues(merged)
	if mode == "selfSigned" {
		if settings["caSecret"] != nil && settings["caSecret"] != "" || settings["caBundle"] != nil && settings["caBundle"] != "" {
			return nil, fmt.Errorf("CA Secret and bundle require certificate mode caSecret or issuerRef")
		}
		if ref, ok := settings["issuerRef"].(map[string]any); ok && stringValue(ref["name"]) != "" {
			return nil, fmt.Errorf("an external issuer reference requires certificate mode issuerRef")
		}
		return nil, nil
	}
	modeAuth, err := radiusActionMode(selected, merged, nil, options.Radius.ChartOptions, options.RadiusInstalled || options.RadiusReleaseValues != nil)
	if err != nil {
		return nil, err
	}
	if modeAuth == authz.ModeOff {
		return nil, fmt.Errorf("dedicated CA certificates require global.rbac.dryRun=true or global.rbac.enabled=true")
	}
	if mode == "issuerRef" {
		return nil, i.prepareIssuerCertificates(settings, current, deployed)
	}
	secretName, ok := settings["caSecret"].(string)
	if !ok || secretName == "" {
		return nil, fmt.Errorf("certificate mode caSecret requires a signing Secret name")
	}
	if err := validateCASecretName(secretName); err != nil {
		return nil, err
	}
	// The chart rejects this combination; check it before the public settings are normalized and the name is dropped.
	if ref, ok := settings["issuerRef"].(map[string]any); ok && stringValue(ref["name"]) != "" {
		return nil, fmt.Errorf("caSecret must not specify issuerRef.name; an external issuer requires certificate mode issuerRef")
	}
	if deployed != nil {
		if err := unchangedCertificateReference(deployed, merged); err != nil {
			return nil, fmt.Errorf("the installed chart selects different certificate settings: %w", err)
		}
	}
	client, err := i.certificateClient(kubeContext)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate Kubernetes client: %w", err)
	}
	plan := &certificatePlan{client: client, namespace: options.Radius.Namespace}
	existing, err := client.CoreV1().Secrets(plan.namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil && (!apierrors.IsNotFound(err) || o.CACert == "") {
		return nil, fmt.Errorf("cannot read signing CA Secret %s/%s; check that it exists and that access is permitted", plan.namespace, secretName)
	}
	if err == nil {
		if existing.DeletionTimestamp != nil {
			return nil, fmt.Errorf("signing CA Secret is being deleted")
		}
		if existing.Type != corev1.SecretTypeTLS {
			return nil, fmt.Errorf("signing CA Secret must have type kubernetes.io/tls")
		}
		if o.CACert != "" && (!bytes.Equal(existing.Data[corev1.TLSCertKey], certPEM) || !bytes.Equal(existing.Data[corev1.TLSPrivateKeyKey], keyPEM)) {
			return nil, fmt.Errorf("imported CA Secret already exists with different content; it will not be overwritten")
		}
		certPEM, keyPEM = existing.Data[corev1.TLSCertKey], existing.Data[corev1.TLSPrivateKeyKey]
		plan.signingSecret = existing.DeepCopy()
	} else {
		plan.secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: plan.namespace},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
		}
	}
	signingCA, err = validateSigningCA(certPEM, keyPEM, time.Now())
	if err != nil {
		return nil, err
	}
	plan.chain, err = parseSigningCertificates(certPEM, time.Now())
	if err != nil {
		return nil, err
	}
	bundle := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signingCA.Raw}))
	// Explicit Helm bundles and stored trust must identify exactly this CA, even if PEM whitespace differs.
	if raw, exists := certificateValues(current)["caBundle"]; exists {
		text, ok := raw.(string)
		if !ok || !sameCACertificate(text, signingCA) {
			return nil, fmt.Errorf("CA trust bundle must contain exactly the dedicated signing CA; changing trust requires coordinated CA migration")
		}
	}
	if o.CACert == "" && o.CASecret == "" {
		raw, ok := settings["caBundle"].(string)
		if !ok || !sameCACertificate(raw, signingCA) {
			return nil, fmt.Errorf("CA trust bundle must contain exactly the dedicated signing CA; changing trust requires coordinated CA migration")
		}
	}
	setCertificateValues(current, map[string]any{"mode": "caSecret", "caSecret": secretName, "caBundle": pinnedCABundle(deployed, signingCA, strings.TrimSpace(bundle))})
	if time.Until(signingCA.NotAfter) <= 30*24*time.Hour {
		i.logInfo("Warning: dedicated signing CA expires within 30 days. Arrange coordinated CA rotation before it expires.")
	}
	return plan, nil
}

func issuerReference(settings map[string]any) (certificateIssuerReference, error) {
	raw, ok := settings["issuerRef"].(map[string]any)
	if !ok {
		return certificateIssuerReference{}, fmt.Errorf("issuerRef requires group cert-manager.io and an existing Issuer or ClusterIssuer name")
	}
	if group, specified := raw["group"]; specified && group != "cert-manager.io" {
		return certificateIssuerReference{}, fmt.Errorf("issuerRef requires group cert-manager.io")
	}
	kind, kindOK := raw["kind"].(string)
	// Direct Helm releases may store only name, inheriting these fixed chart defaults.
	if _, specified := raw["kind"]; !specified {
		kind, kindOK = "Issuer", true
	}
	name, nameOK := raw["name"].(string)
	if !kindOK || !nameOK {
		return certificateIssuerReference{}, fmt.Errorf("issuerRef requires string kind and name")
	}
	return parseCertificateIssuer(kind + "/" + name)
}

func (i *Impl) prepareIssuerCertificates(settings, current, deployed map[string]any) error {
	if settings["caSecret"] != nil && settings["caSecret"] != "" {
		return fmt.Errorf("issuerRef must not specify a signing Secret; the private key stays with the external issuer")
	}
	issuer, err := issuerReference(settings)
	if err != nil {
		return err
	}
	bundle, ok := settings["caBundle"].(string)
	if !ok {
		return fmt.Errorf("issuerRef requires exactly one public dedicated CA certificate in caBundle")
	}
	ca, err := validatePublicCA([]byte(bundle), time.Now())
	if err != nil {
		return err
	}
	pinned := map[string]any{"mode": "issuerRef"}
	pinned["issuerRef"] = map[string]any{"group": issuer.Group, "kind": issuer.Kind, "name": issuer.Name}
	canonical := strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})))
	pinned["caBundle"] = pinnedCABundle(deployed, ca, canonical)
	setCertificateValues(current, pinned)
	if time.Until(ca.NotAfter) <= 30*24*time.Hour {
		i.logInfo("Warning: dedicated signing CA expires within 30 days. Arrange coordinated CA rotation before it expires.")
	}
	return nil
}

func (i *Impl) prepareOrdinaryCertificates(ctx context.Context, options *ClusterOptions, selected *chart.Chart, source *helm.Configuration, current map[string]any, kubeContext string, installed bool) (*certificateTarget, *certificatePlan, []*releasev1.Release, error) {
	target, plan, history, err := i.selectActionCertificates(ctx, options, selected, source, current, kubeContext, installed)
	if err != nil {
		return nil, nil, nil, err
	}
	if target.mode == authz.ModeOff {
		if target.Mode != "selfSigned" {
			if _, err := checkSteadyBYOCertificates(history, target.Values, options.Radius.Namespace); err != nil {
				return nil, nil, nil, err
			}
		}
		return target, plan, history, nil
	}
	// Apply the transition policy of the upgrade, without the writes it makes for a target with authorization off.
	if err := i.checkCertificateTransition(ctx, *options, kubeContext, history, target); err != nil {
		return nil, nil, nil, err
	}
	return target, plan, history, nil
}

func (i *Impl) selectActionCertificates(ctx context.Context, options *ClusterOptions, selected *chart.Chart, source *helm.Configuration, current map[string]any, kubeContext string, installed bool) (*certificateTarget, *certificatePlan, []*releasev1.Release, error) {
	var history []*releasev1.Release
	var deployed map[string]any
	var baseline *releasev1.Release
	var prior *chartAuthSettings
	var deployedVersion int
	var failedBootstrap *releasev1.Release
	if installed {
		var err error
		history, err = i.Helm.RunHelmHistory(source, options.Radius.ReleaseName)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cannot read Radius history for certificate selection: %w", err)
		}
		baseline, err = certificatePolicyBaseline(*options, history)
		if err != nil {
			return nil, nil, nil, err
		}
		options.RadiusReleaseChart, options.RadiusReleaseValues = baseline.Chart, baseline.Config
		if revisionStatus(baseline) == releasecommon.StatusFailed && options.Radius.Reinstall {
			failedBootstrap = baseline
		} else if revisionStatus(baseline) != releasecommon.StatusDeployed {
			return nil, nil, nil, fmt.Errorf("cannot establish deployed TLS provider: no deployed Radius revision")
		}
		settings, err := historicalProviderSettings(baseline)
		if err != nil {
			return nil, nil, nil, err
		}
		prior = &settings
		deployedVersion = baseline.Version
		options.RadiusInstalled = true
		deployed = resolveEffectiveChartValues(baseline.Chart.Values, nil, baseline.Config)
	}
	_, settings, err := i.prepareTLSProvider(*options, selected, current, prior)
	if err != nil {
		return nil, nil, nil, err
	}
	options.TLS.transition = nil
	if prior != nil && (prior.provider != settings.provider || options.TLS.ConfirmOutage) {
		options.TLS.transition = &providerTransitionRequest{Source: prior.provider, Target: settings.provider,
			Mode: settings.mode, BaselineRevision: deployedVersion, ConfirmOutage: options.TLS.ConfirmOutage}
	}
	target, plan, err := i.prepareSelectedCertificates(ctx, *options, selected, current, kubeContext, deployed)
	if err != nil {
		return nil, nil, nil, err
	}
	if transition := options.TLS.transition; transition != nil {
		// The effective certificate mode is final only here; refuse before any staging write.
		transition.CertificateMode = target.Mode
		if err := checkProviderTransitionRequest(*transition); transition.Source != transition.Target && err != nil {
			return nil, nil, nil, err
		}
	}
	var recheckBootstrap func() error
	// Off installs never publish a bootstrap journal. The bootstrap preparation
	// still rejects unfinished transactions before an Off retry can proceed.
	if failedBootstrap != nil && (prior.mode != authz.ModeOff || target.mode != authz.ModeOff) {
		recheckBootstrap, err = i.failedBootstrapRetry(ctx, *options, selected, target, failedBootstrap, kubeContext)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if installed {
		// Helm may fall back to a failed revision for values, but only a deployed revision supersedes earlier attempts.
		if err := checkAttemptedCertificateSelections(history, lastDeployedRevision(history), target.Values, target.mode); err != nil {
			return nil, nil, nil, err
		}
		if plan == nil {
			plan = &certificatePlan{}
		}
		version := latestRevision(history).Version
		plan.recheck = func() error {
			revisions, err := i.Helm.RunHelmHistory(source, options.Radius.ReleaseName)
			if err != nil {
				return err
			}
			baseline, err := certificatePolicyBaseline(*options, revisions)
			if err != nil {
				return err
			}
			if baseline.Version != deployedVersion || latestRevision(revisions).Version != version {
				return fmt.Errorf("Radius revision changed since certificate preflight; retry the operation")
			}
			if failedBootstrap != nil {
				if !reflect.DeepEqual(baseline, failedBootstrap) {
					return fmt.Errorf("failed bootstrap release changed since certificate preflight; retry the identical install")
				}
				if recheckBootstrap != nil {
					if err := recheckBootstrap(); err != nil {
						return err
					}
				}
			} else if revisionStatus(baseline) != releasecommon.StatusDeployed {
				return fmt.Errorf("Radius revision changed since certificate preflight; retry the operation")
			}
			return plan.recheckSigningSecret(ctx)
		}
	}
	return target, plan, history, nil
}

// Pre-selection charts declared at most the selfSigned mode, without dedicated CA settings.
func selfSignedOnly(values map[string]any) bool {
	settings := certificateValues(values)
	return len(settings) == 0 || (len(settings) == 1 && settings["mode"] == "selfSigned")
}

func (plan *certificatePlan) recheckSigningSecret(ctx context.Context) error {
	if plan == nil || plan.signingSecret == nil {
		return nil
	}
	snapshot := plan.signingSecret
	secret, err := plan.client.CoreV1().Secrets(plan.namespace).Get(ctx, snapshot.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("cannot recheck the selected signing Secret: %w", err)
	}
	if secret.UID != snapshot.UID || secret.ResourceVersion != snapshot.ResourceVersion || secret.Type != snapshot.Type || secret.DeletionTimestamp != nil || !reflect.DeepEqual(secret.Data, snapshot.Data) {
		return fmt.Errorf("signing Secret changed since certificate preflight; retry the operation")
	}
	return nil
}

func selectedCertificateValues(options ClusterOptions, selected *chart.Chart, current map[string]any) (map[string]any, authz.Mode, error) {
	stored := options.RadiusReleaseValues
	if options.ResetValues {
		stored = nil
	}
	mode, err := radiusActionMode(selected, current, stored, options.Radius.ChartOptions, options.RadiusInstalled || options.RadiusReleaseValues != nil)
	return resolveEffectiveChartValues(selected.Values, stored, current), mode, err
}

func certificatePolicyBaseline(options ClusterOptions, history []*releasev1.Release) (*releasev1.Release, error) {
	baseline := latestRevision(history)
	if baseline == nil {
		return nil, fmt.Errorf("Radius release history is empty; recover the installed release before certificate validation")
	}
	if revisionStatus(baseline).IsPending() {
		return nil, fmt.Errorf("live certificate validation failed: another operation is in progress on the Radius release")
	}
	if status := revisionStatus(baseline); status != releasecommon.StatusDeployed {
		if deployed := lastDeployedRevision(history); deployed != nil {
			baseline = deployed
		} else if status != releasecommon.StatusFailed && status != releasecommon.StatusSuperseded {
			return nil, fmt.Errorf("no deployed Radius revision is available for certificate selection")
		}
	}
	if !reflect.DeepEqual(copyValues(baseline.Config), copyValues(options.RadiusReleaseValues)) {
		return nil, fmt.Errorf("stored Radius settings changed since preflight; retry to validate the current issuer, trust")
	}
	if options.RadiusReleaseChart != nil && !reflect.DeepEqual(options.RadiusReleaseChart, baseline.Chart) {
		return nil, fmt.Errorf("stored Radius chart changed since preflight; retry to validate the current issuer, trust")
	}
	if baseline.Chart == nil {
		return nil, fmt.Errorf("stored Radius chart is missing; recover the installed issuer settings before upgrading")
	}
	return baseline, nil
}

func sameCACertificate(text string, signingCA *x509.Certificate) bool {
	certs, err := parseCertificateBundlePEM([]byte(text))
	return err == nil && len(certs) == 1 && bytes.Equal(certs[0].Raw, signingCA.Raw)
}

// Helm compares the trimmed public pin as text, including interior CRLFs.
func pinnedCABundle(deployed map[string]any, ca *x509.Certificate, canonical string) string {
	if text := stringValue(certificateValues(deployed)["caBundle"]); deployed != nil && sameCACertificate(text, ca) {
		return strings.TrimSpace(text)
	}
	return canonical
}

func (i *Impl) applyCertificatePlan(ctx context.Context, plan *certificatePlan) error {
	if plan == nil || plan.secret == nil {
		return nil
	}
	if plan.requiresLease && plan.beforeWrite == nil {
		return fmt.Errorf("certificate import for a transition requires the lifecycle's active Lease write guard")
	}
	if plan.beforeWrite != nil {
		if err := plan.beforeWrite(ctx); err != nil {
			return fmt.Errorf("certificate import write guard: %w", err)
		}
	}
	_, err := plan.client.CoreV1().Namespaces().Get(ctx, plan.namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if plan.beforeWrite != nil {
			if err := plan.beforeWrite(ctx); err != nil {
				return fmt.Errorf("certificate import namespace write guard: %w", err)
			}
		}
		_, err = plan.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: plan.namespace}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("cannot prepare namespace for imported CA Secret; check namespace permissions")
	}
	if plan.beforeWrite != nil {
		if err := plan.beforeWrite(ctx); err != nil {
			return fmt.Errorf("certificate import Secret write guard: %w", err)
		}
	}
	_, err = plan.client.CoreV1().Secrets(plan.namespace).Create(ctx, plan.secret, metav1.CreateOptions{})
	if err != nil {
		// Never update or adopt an existing object, including one created between preflight and apply.
		return fmt.Errorf("cannot create imported CA Secret %s/%s; no existing Secret was overwritten. Check permissions and retry the same command to validate any retained Secret", plan.namespace, plan.secret.Name)
	}
	i.logInfo("Imported signing CA into Secret %s/%s outside Helm ownership. It is retained on failure and uninstall; retry the same files after a failure. Back up the key and remove the Secret manually only after no issuer uses it.", plan.namespace, plan.secret.Name)
	return nil
}

// An external issuer and its cert-manager installation remain operator-managed.
func (i *Impl) ensureSelectedCertManager(ctx context.Context, target *certificateTarget, options ClusterOptions, kubeContext string, defaults, stored, userValues map[string]any, upgrade bool, render renderRadiusManifest, bootstrap bool) error {
	var checkProvider func() error
	if target.Provider == "external" && target.mode != authz.ModeOff && !bootstrap {
		checkProvider = func() error { return target.checkProviderRender(ctx, render) }
	}
	if target.Mode == "issuerRef" {
		if err := i.checkInstalledCertManagerReady(ctx, kubeContext, options.Radius.Namespace); err != nil {
			return err
		}
	} else if err := i.ensureCertManagerForRender(ctx, options, kubeContext, defaults, stored, userValues, upgrade, checkProvider); err != nil {
		return err
	}
	// After bootstrap, lookups can resolve the newly installed resources. Do not
	// reuse this render for trust staging after controller migration.
	if checkProvider != nil {
		return checkProvider()
	}
	return nil
}

// checkSteadyBYOTarget runs, for a steady BYO target, the read-only render, APIService ownership and rendered-trust
// checks that stageOrdinaryCertificates repeats before Helm. Preflight runs them, and install and upgrade run them
// before they change cert-manager, Contour or the controller, so a foreign or rerouted APIService or changed BYO
// wiring or trust refuses the same way in both and leaves the dependencies unchanged.
func (i *Impl) checkSteadyBYOTarget(ctx context.Context, target *certificateTarget, options ClusterOptions, kubeContext string, render renderRadiusManifest) error {
	if target.steady == nil || target.mode == authz.ModeOff {
		return nil
	}
	if err := target.checkActionRender(ctx, render); err != nil {
		return err
	}
	if err := i.checkBYOUCPAPIService(ctx, kubeContext, options.Radius.Namespace, options.Radius.ReleaseName); err != nil {
		return err
	}
	return checkRenderedBYO(ctx, render, target.steady, target.Values, options.Radius.Namespace)
}

// CheckRadiusCertificates validates the upgrade's certificate settings without creating Secrets.
func (i *Impl) CheckRadiusCertificates(ctx context.Context, options ClusterOptions, kubeContext string) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	if options.Certificates.RotationPhase != "" || options.Certificates.RotateCA {
		return i.runCertificateRotation(ctx, options, kubeContext, true)
	}
	if options.TLS.ConfirmOutage {
		ctx = withProviderTransitionConsent(ctx)
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, options.Radius.Namespace, "upgrade preflight", nil); err != nil {
		return err
	}
	chart, configuration, current, err := prepareRadiusChart(ctx, NewHelmAction(i.Helm), options.Radius, kubeContext)
	if err != nil {
		return err
	}
	target, _, history, err := i.prepareOrdinaryCertificates(ctx, &options, chart, configuration, current, kubeContext, true)
	if err != nil {
		return err
	}
	if transition := options.TLS.transition; transition != nil {
		return i.checkProviderTransitionPreflight(ctx, options, kubeContext, chart, history, target, *transition)
	}
	if target.Mode == "issuerRef" {
		if err := i.checkInstalledCertManagerReady(ctx, kubeContext, options.Radius.Namespace); err != nil {
			return err
		}
	}
	render := renderOnce(i.renderRadiusUpgrade(kubeContext, configuration, chart, current, options.Radius.ReleaseName, options.Radius.Namespace, !options.ResetValues))
	if _, _, err := render(ctx); err != nil {
		return err
	}
	if err := target.checkActionRender(ctx, render); err != nil {
		return err
	}
	if err := i.checkSteadyBYOTarget(ctx, target, options, kubeContext, render); err != nil {
		return err
	}
	// issuerRef already checked the installed cert-manager above. Other active modes use the read-only form of the
	// dependency check UpgradeRadius runs, so a pending or unusable cert-manager fails here too.
	if target.Mode != "issuerRef" && target.mode != authz.ModeOff {
		return i.prepareCertManager(ctx, options, kubeContext, certManagerUpgradePreflight, nil)
	}
	return nil
}

// checkProviderTransitionPreflight is the read-only form of UpgradeRadius for a
// consented TLS provider transition. The chart renders a provider change only while
// its journal is applying, so this runs the executor's admission, which refuses what
// the transition would refuse before its first write, instead of a source-state render.
func (i *Impl) checkProviderTransitionPreflight(ctx context.Context, options ClusterOptions, kubeContext string, selected *chart.Chart, history []*releasev1.Release, target *certificateTarget, transition providerTransitionRequest) error {
	if err := i.guardCertificateRotation(ctx, kubeContext, options.Radius.Namespace, "upgrade preflight", selected); err != nil {
		return err
	}
	if err := i.checkProviderBeforeChange(ctx, kubeContext, options, "upgrade preflight", selected, history, target.Values, nil); err != nil {
		return err
	}
	executor, err := i.providerTransitionExecutor(kubeContext, options)
	if err != nil {
		return err
	}
	executor.selected, executor.values = selected, target.Values
	if err := executor.preflight(ctx, transition); err != nil {
		return err
	}
	// The request check refuses Off, so the target always needs a usable cert-manager.
	if target.Mode == "issuerRef" {
		return i.checkInstalledCertManagerReady(ctx, kubeContext, options.Radius.Namespace)
	}
	return i.prepareCertManager(ctx, options, kubeContext, certManagerUpgradePreflight, nil)
}

func (t *certificateTarget) checkActionRender(ctx context.Context, render renderRadiusManifest) error {
	if t.Mode != "selfSigned" {
		manifest, applied, err := render(ctx)
		if err != nil || !applied {
			return err
		}
		if err := t.checkRenderedSelection(manifest); err != nil {
			return err
		}
	}
	return t.checkProviderRender(ctx, render)
}

// stageOrdinaryCertificates checks the action Helm will apply after controller migration.
// The standalone preflight checks that render without migrating or staging anything.
func (i *Impl) stageOrdinaryCertificates(ctx context.Context, options ClusterOptions, kubeContext string, conf *helm.Configuration, target *certificateTarget, plan *certificatePlan, upgrade bool, render renderRadiusManifest) error {
	render = renderOnce(render)
	if err := target.checkActionRender(ctx, render); err != nil {
		return err
	}
	ctx = withRenderCheck(ctx, target.checkActionRender)
	if plan != nil && plan.recheck != nil {
		if err := plan.recheck(); err != nil {
			return err
		}
	}
	if err := i.applyCertificatePlan(ctx, plan); err != nil {
		return err
	}
	if err := i.stageCertificateTarget(ctx, options, kubeContext, conf, target.Values, target.mode, upgrade, render); err != nil {
		return err
	}
	// Staging can finish without observing the context, such as when authorization stays off, and Helm does not take
	// it, so stop before the caller dispatches Helm when the command was canceled.
	return ctx.Err()
}
