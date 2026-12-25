package cmd

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/controlplane"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	certificateReadTimeout = 5 * time.Minute
	// certificateReplaceRPCTimeout outlasts Navigator's own limit for one order.
	certificateReplaceRPCTimeout = 16 * time.Minute
)

const (
	certificateCurrent    = "current"
	certificateSuperseded = "superseded"
)

// Results of one certificate in a replace or revoke run.
const (
	certificateReplaceable    = "would_replace"
	certificateReplaced       = "replaced"
	certificateAlreadyNew     = "already_replaced"
	certificateRevocable      = "would_revoke"
	certificateForcedRevoking = "would_revoke_forced"
	certificateRevokedResult  = "revoked"
	certificateRefused        = "refused"
	certificateFailed         = "failed"
	certificateNotTried       = "not_attempted"
)

type adminCertificatesClient interface {
	ListCertificates(ctx context.Context, req *dnspb.ListCertificatesRequest) (*dnspb.ListCertificatesResponse, error)
	ReplaceCertificate(ctx context.Context, req *dnspb.ReplaceCertificateRequest) (*dnspb.ReplaceCertificateResponse, error)
	GetCertificateServing(ctx context.Context, req *dnspb.GetCertificateServingRequest) (*dnspb.GetCertificateServingResponse, error)
	RevokeCertificate(ctx context.Context, req *dnspb.RevokeCertificateRequest) (*dnspb.RevokeCertificateResponse, error)
}

type certificateSelection struct {
	Bundles []string
	Domains []string
	Keys    []string // SHA-256 of the DER public key, lowercase hex
	All     bool
}

func (s certificateSelection) empty() bool {
	return !s.All && len(s.Bundles) == 0 && len(s.Domains) == 0 && len(s.Keys) == 0
}

func (s certificateSelection) matches(record *dnspb.CertificateRecord) bool {
	ref := record.GetRef()
	return s.All ||
		(ref.GetKind() == "tls_bundle" && slices.Contains(s.Bundles, ref.GetSubject())) ||
		slices.Contains(s.Keys, ref.GetPublicKeySha256()) ||
		slices.ContainsFunc(s.Domains, func(domain string) bool { return slices.Contains(record.GetDomains(), domain) })
}

type certificateRunOptions struct {
	Selection certificateSelection
	Apply     bool
	Yes       bool
	Force     bool
	JSON      bool
	In        io.Reader
	ErrOut    io.Writer
}

type certificateResult struct {
	Kind            string                       `json:"kind"`
	Subject         string                       `json:"subject"`
	TenantID        string                       `json:"tenant_id,omitempty"`
	PublicKeySHA256 string                       `json:"public_key_sha256"`
	Serial          string                       `json:"serial"`
	Result          string                       `json:"result"`
	NewKeySHA256    string                       `json:"new_public_key_sha256,omitempty"`
	Reason          string                       `json:"reason,omitempty"`
	Endpoints       []*dnspb.CertificateEndpoint `json:"endpoints,omitempty"`

	ref *dnspb.CertificateRef
}

type certificateRunReport struct {
	Mode          string               `json:"mode"` // preview, apply or status
	Certificates  []*certificateResult `json:"certificates"`
	UnmatchedKeys []string             `json:"unmatched_public_keys,omitempty"`
}

func newAdminCertificatesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "certificates",
		Short: "List, replace and revoke the public TLS certificates Navigator holds",
		Long: `List, replace and revoke the public TLS certificates Navigator holds.

Replace a certificate whose private key may be known to someone else, wait until
its replacement is served, then revoke the old one:

  frameworks admin certificates replace --public-key-file keys.txt --apply
  frameworks admin certificates status  --public-key-file keys.txt
  frameworks admin certificates revoke  --public-key-file keys.txt --apply

A node whose keys may be exposed needs a new node identity first, otherwise the
old identity can still receive the replacement.`,
	}
	cmd.AddCommand(newAdminCertificatesListCmd(), newAdminCertificatesReplaceCmd(), newAdminCertificatesStatusCmd(), newAdminCertificatesRevokeCmd())
	return cmd
}

type certificateSelectionFlags struct {
	bundles, domains []string
	keyFile          string
	all              bool
}

func (f *certificateSelectionFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringSliceVar(&f.bundles, "bundle", nil, "TLS bundle ID, such as cluster:<slug> or tenant:<id>; repeatable")
	cmd.Flags().StringSliceVar(&f.domains, "domain", nil, "name on the certificate, such as a custom domain; repeatable")
	cmd.Flags().StringVar(&f.keyFile, "public-key-file", "", "file with PEM public keys or certificates, or one SHA-256 public key fingerprint in hex per line, # starts a comment; - reads standard input")
	cmd.Flags().BoolVar(&f.all, "all", false, "select every certificate")
}

func (f *certificateSelectionFlags) selection(cmd *cobra.Command, required bool) (certificateSelection, error) {
	selection := certificateSelection{All: f.all}
	for _, bundle := range f.bundles {
		selection.Bundles = append(selection.Bundles, strings.TrimSpace(bundle))
	}
	for _, domain := range f.domains {
		selection.Domains = append(selection.Domains, strings.Trim(strings.ToLower(strings.TrimSpace(domain)), "."))
	}
	if f.keyFile != "" {
		in, closeFile, err := openInputFile(cmd, f.keyFile)
		if err != nil {
			return selection, err
		}
		defer closeFile()
		if selection.Keys, err = readPublicKeyFingerprints(in); err != nil {
			return selection, fmt.Errorf("--public-key-file: %w", err)
		}
	}
	if selection.empty() {
		if required {
			return selection, fmt.Errorf("select certificates with --bundle, --domain, --public-key-file or --all")
		}
		selection.All = true
	}
	return selection, nil
}

// readPublicKeyFingerprints reads PEM public keys and certificates, or
// fingerprints of one per line. It refuses a private key, which this command
// has no use for.
func readPublicKeyFingerprints(in io.Reader) ([]string, error) {
	data, err := io.ReadAll(io.LimitReader(in, 16<<20))
	if err != nil {
		return nil, err
	}
	var keys []string
	if strings.Contains(string(data), "-----BEGIN ") {
		keys, err = fingerprintPEM(data)
	} else {
		keys, err = parseFingerprints(string(data))
	}
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("no public key found")
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

func fingerprintPEM(data []byte) ([]string, error) {
	var keys []string
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			if strings.TrimSpace(string(data)) != "" {
				return nil, fmt.Errorf("unreadable text after %d PEM blocks", len(keys))
			}
			return keys, nil
		}
		data = rest
		der := block.Bytes
		switch block.Type {
		case "PUBLIC KEY":
			if _, err := x509.ParsePKIXPublicKey(der); err != nil {
				return nil, fmt.Errorf("parse public key: %w", err)
			}
		case "CERTIFICATE":
			certificate, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, fmt.Errorf("parse certificate: %w", err)
			}
			der = certificate.RawSubjectPublicKeyInfo
		default:
			return nil, fmt.Errorf("a %s block is not a public key; give the public key only", block.Type)
		}
		digest := sha256.Sum256(der)
		keys = append(keys, hex.EncodeToString(digest[:]))
	}
}

func parseFingerprints(text string) ([]string, error) {
	var keys []string
	for number, line := range strings.Split(text, "\n") {
		value, _, _ := strings.Cut(line, "#")
		if value = strings.ToLower(strings.TrimSpace(value)); value == "" {
			continue
		}
		value = strings.ReplaceAll(strings.TrimPrefix(value, "sha256:"), ":", "")
		if raw, err := hex.DecodeString(value); err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("line %d is not a SHA-256 fingerprint in hex", number+1)
		}
		keys = append(keys, value)
	}
	return keys, nil
}

func adminNavigatorClient(ctx context.Context) (*navigator.Client, func(), error) {
	cliCtx, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err = ensureContextServiceToken(ctx, &cliCtx); err != nil {
		return nil, nil, err
	}
	ep, err := controlplane.ResolveGRPC(ctx, cliCtx, "navigator")
	if err != nil {
		return nil, nil, err
	}
	client, err := navigator.NewClient(navigator.Config{
		Addr:          ep.Address,
		Timeout:       certificateReplaceRPCTimeout,
		ServiceToken:  cliCtx.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    firstNonEmpty(ep.CACertFile, os.Getenv("GRPC_TLS_CA_PATH")),
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	})
	if err != nil {
		ep.Cleanup()
		return nil, nil, fmt.Errorf("connect to Navigator: %w", err)
	}
	return client, func() { _ = client.Close(); ep.Cleanup() }, nil
}

func newAdminCertificatesListCmd() *cobra.Command {
	var flags certificateSelectionFlags
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List certificates with their public key fingerprint, serial, issuer and expiry",
		Args:  cobra.NoArgs,
		RunE:  certificateRun(&flags, &certificateRunOptions{}, false, runCertificatesList),
	}
	flags.register(cmd)
	return cmd
}

func newAdminCertificatesReplaceCmd() *cobra.Command {
	var flags certificateSelectionFlags
	var opts certificateRunOptions
	cmd := &cobra.Command{
		Use:   "replace",
		Short: "Preview or order replacements on a new key",
		Long: `Preview or order replacements on a new key.

Without --apply the command only lists the selected certificates. Each
replacement goes through Navigator's normal issuance and reaches edges, Foghorn
and ingress hosts by their normal refresh. The old certificate stays valid, and
known to Navigator, until it is revoked or expires. A failed certificate does
not stop the others.

With --public-key-file a rerun is safe: a certificate that is already on another
key is left alone. With --bundle, --domain or --all every run with --apply
orders a new certificate.`,
		Args: cobra.NoArgs,
		RunE: certificateRun(&flags, &opts, true, runCertificatesReplace),
	}
	flags.register(cmd)
	cmd.Flags().BoolVar(&opts.Apply, "apply", false, "order the replacements; without it the command only previews")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "skip the typed confirmation of --apply")
	return cmd
}

func newAdminCertificatesStatusCmd() *cobra.Command {
	var flags certificateSelectionFlags
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Connect to the edges, Foghorn and ingress hosts and show which key each one serves",
		Args:  cobra.NoArgs,
		RunE:  certificateRun(&flags, &certificateRunOptions{}, true, runCertificatesStatus),
	}
	flags.register(cmd)
	return cmd
}

func newAdminCertificatesRevokeCmd() *cobra.Command {
	var flags certificateSelectionFlags
	var opts certificateRunOptions
	cmd := &cobra.Command{
		Use:   "revoke",
		Short: "Preview or revoke replaced certificates with the reason keyCompromise",
		Long: `Preview or revoke replaced certificates with the reason keyCompromise.

Only a certificate that was replaced can be revoked. Without --apply the command
shows for each one whether its replacement is served. With --apply it refuses a
certificate that an endpoint still serves, or whose replacement is not proven to
be served everywhere it belongs. --force revokes those too: clients that check
revocation then fail on an endpoint that still serves the old certificate.
Revocation cannot be undone. A rerun is safe.`,
		Args: cobra.NoArgs,
		RunE: certificateRun(&flags, &opts, true, runCertificatesRevoke),
	}
	flags.register(cmd)
	cmd.Flags().BoolVar(&opts.Apply, "apply", false, "revoke the certificates; without it the command only previews")
	cmd.Flags().BoolVar(&opts.Force, "force", false, "revoke although the replacement is not proven to be served")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "skip the typed confirmation of --apply")
	return cmd
}

func certificateRun(flags *certificateSelectionFlags, opts *certificateRunOptions, selectionRequired bool, run func(context.Context, io.Writer, adminCertificatesClient, certificateRunOptions) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		if flags.keyFile == "-" && opts.Apply && !opts.Yes {
			return fmt.Errorf("--public-key-file - leaves no input to confirm on; use a file, or --yes")
		}
		selection, err := flags.selection(cmd, selectionRequired)
		if err != nil {
			return err
		}
		client, cleanup, err := adminNavigatorClient(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		opts.Selection, opts.JSON = selection, output == "json"
		opts.In, opts.ErrOut = cmd.InOrStdin(), cmd.ErrOrStderr()
		return run(cmd.Context(), cmd.OutOrStdout(), client, *opts)
	}
}

// selectCertificates returns the matching certificates and the selected public
// keys that no certificate has.
func selectCertificates(ctx context.Context, client adminCertificatesClient, selection certificateSelection) ([]*dnspb.CertificateRecord, []string, error) {
	listCtx, cancel := context.WithTimeout(ctx, certificateReadTimeout)
	defer cancel()
	resp, err := client.ListCertificates(listCtx, &dnspb.ListCertificatesRequest{})
	if status.Code(err) == codes.Unimplemented {
		return nil, nil, fmt.Errorf("this Navigator cannot administer certificates yet; upgrade the platform first")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list certificates: %w", err)
	}
	var selected []*dnspb.CertificateRecord
	unmatched := slices.Clone(selection.Keys)
	for _, record := range resp.GetCertificates() {
		if selection.matches(record) {
			selected = append(selected, record)
			unmatched = slices.DeleteFunc(unmatched, func(key string) bool { return key == record.GetRef().GetPublicKeySha256() })
		}
	}
	return selected, unmatched, nil
}

func runCertificatesList(ctx context.Context, w io.Writer, client adminCertificatesClient, opts certificateRunOptions) error {
	records, unmatched, err := selectCertificates(ctx, client, opts.Selection)
	if err != nil {
		return err
	}
	if opts.JSON {
		return writeCertificatesJSON(w, map[string]any{"certificates": records, "unmatched_public_keys": unmatched})
	}
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "SUBJECT\tSTATE\tPUBLIC KEY SHA-256\tSERIAL\tISSUER\tEXPIRES\tNAMES")
	for _, record := range records {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", certificateSubject(record.GetRef()), record.GetState(),
			record.GetRef().GetPublicKeySha256(), record.GetSerial(), record.GetIssuer(),
			time.Unix(record.GetExpiresAt(), 0).UTC().Format("2006-01-02"), strings.Join(record.GetDomains(), ","))
	}
	if err = table.Flush(); err != nil {
		return err
	}
	writeUnmatchedKeys(w, unmatched)
	return nil
}

func runCertificatesReplace(ctx context.Context, w io.Writer, client adminCertificatesClient, opts certificateRunOptions) error {
	records, unmatched, err := selectCertificates(ctx, client, opts.Selection)
	if err != nil {
		return err
	}
	report := &certificateRunReport{Mode: "preview", UnmatchedKeys: unmatched}
	pending := 0
	for _, record := range records {
		result := newCertificateResult(record)
		switch {
		case record.GetState() == certificateCurrent:
			result.Result = certificateReplaceable
			pending++
		case slices.Contains(opts.Selection.Keys, record.GetRef().GetPublicKeySha256()):
			result.Result = certificateAlreadyNew
		default:
			continue
		}
		report.Certificates = append(report.Certificates, result)
	}
	if !opts.Apply || pending == 0 {
		return finishCertificateRun(w, opts, report)
	}
	if err = confirmCertificateRun(opts, report, "replace", pending); err != nil {
		return err
	}
	for _, result := range report.Certificates {
		if result.Result != certificateReplaceable {
			continue
		}
		if ctx.Err() != nil {
			result.Result, result.Reason = certificateNotTried, ctx.Err().Error()
			continue
		}
		fmt.Fprintf(opts.ErrOut, "Replacing %s...\n", certificateSubject(result.ref))
		callCtx, cancel := context.WithTimeout(ctx, certificateReplaceRPCTimeout)
		resp, replaceErr := client.ReplaceCertificate(callCtx, &dnspb.ReplaceCertificateRequest{Ref: result.ref})
		cancel()
		if replaceErr != nil {
			result.Result, result.Reason = certificateFailed, status.Convert(replaceErr).Message()
			continue
		}
		result.Result, result.NewKeySHA256 = certificateReplaced, resp.GetCurrent().GetRef().GetPublicKeySha256()
		if !resp.GetReplaced() {
			result.Result = certificateAlreadyNew
		}
	}
	return finishCertificateRun(w, opts, report)
}

func runCertificatesRevoke(ctx context.Context, w io.Writer, client adminCertificatesClient, opts certificateRunOptions) error {
	records, unmatched, err := selectCertificates(ctx, client, opts.Selection)
	if err != nil {
		return err
	}
	report := &certificateRunReport{Mode: "preview", UnmatchedKeys: unmatched}
	pending := 0
	for _, record := range records {
		result := newCertificateResult(record)
		switch record.GetState() {
		case certificateCurrent:
			if !slices.Contains(opts.Selection.Keys, record.GetRef().GetPublicKeySha256()) {
				continue
			}
			result.Result, result.Reason = certificateRefused, "it is the current certificate, replace it first"
		case certificateSuperseded:
			planRevocation(ctx, client, result, opts.Force)
			if result.Result != certificateRefused {
				pending++
			}
		default:
			result.Result = certificateRevokedResult
		}
		report.Certificates = append(report.Certificates, result)
	}
	if !opts.Apply || pending == 0 {
		return finishCertificateRun(w, opts, report)
	}
	if err = confirmCertificateRun(opts, report, "revoke", pending); err != nil {
		return err
	}
	for _, result := range report.Certificates {
		if result.Result != certificateRevocable && result.Result != certificateForcedRevoking {
			continue
		}
		if ctx.Err() != nil {
			result.Result, result.Reason = certificateNotTried, ctx.Err().Error()
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, certificateReadTimeout)
		_, revokeErr := client.RevokeCertificate(callCtx, &dnspb.RevokeCertificateRequest{Ref: result.ref, Force: opts.Force})
		cancel()
		if revokeErr != nil {
			result.Result, result.Reason = certificateFailed, status.Convert(revokeErr).Message()
			continue
		}
		result.Result = certificateRevokedResult
	}
	return finishCertificateRun(w, opts, report)
}

func planRevocation(ctx context.Context, client adminCertificatesClient, result *certificateResult, force bool) {
	serving, err := certificateServing(ctx, client, result.ref)
	result.Result, result.Endpoints, result.Reason = certificateRevocable, serving.GetEndpoints(), serving.GetBlocker()
	if err != nil {
		result.Reason = "what is served could not be checked: " + status.Convert(err).Message()
	}
	switch {
	case result.Reason == "":
	case force:
		result.Result = certificateForcedRevoking
	default:
		result.Result = certificateRefused
	}
}

func runCertificatesStatus(ctx context.Context, w io.Writer, client adminCertificatesClient, opts certificateRunOptions) error {
	records, unmatched, err := selectCertificates(ctx, client, opts.Selection)
	if err != nil {
		return err
	}
	report := &certificateRunReport{Mode: "status", UnmatchedKeys: unmatched}
	for _, record := range records {
		result := newCertificateResult(record)
		result.Result = record.GetState()
		serving, servingErr := certificateServing(ctx, client, record.GetRef())
		result.Endpoints = serving.GetEndpoints()
		if servingErr != nil {
			result.Result, result.Reason = certificateFailed, status.Convert(servingErr).Message()
		} else if record.GetState() == certificateSuperseded {
			result.Reason = serving.GetBlocker()
		}
		report.Certificates = append(report.Certificates, result)
	}
	return finishCertificateRun(w, opts, report)
}

func certificateServing(ctx context.Context, client adminCertificatesClient, ref *dnspb.CertificateRef) (*dnspb.GetCertificateServingResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, certificateReadTimeout)
	defer cancel()
	return client.GetCertificateServing(callCtx, &dnspb.GetCertificateServingRequest{Ref: ref})
}

func newCertificateResult(record *dnspb.CertificateRecord) *certificateResult {
	ref := record.GetRef()
	return &certificateResult{
		Kind: ref.GetKind(), Subject: ref.GetSubject(), TenantID: ref.GetTenantId(),
		PublicKeySHA256: ref.GetPublicKeySha256(), Serial: record.GetSerial(), ref: ref,
	}
}

// confirmCertificateRun prints the plan and asks for the typed count.
func confirmCertificateRun(opts certificateRunOptions, report *certificateRunReport, verb string, pending int) error {
	report.Mode = "apply"
	if opts.Yes {
		return nil
	}
	writeCertificateResults(opts.ErrOut, report)
	phrase := fmt.Sprintf("%s %d", verb, pending)
	fmt.Fprintf(opts.ErrOut, "\nType %q to confirm: ", phrase)
	typed, err := bufio.NewReader(opts.In).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read confirmation: %w; nothing was changed", err)
	}
	if strings.TrimSpace(typed) != phrase {
		return fmt.Errorf("confirmation does not match; nothing was changed")
	}
	return nil
}

// finishCertificateRun prints every result and fails when a certificate was
// refused, failed or not attempted.
func finishCertificateRun(w io.Writer, opts certificateRunOptions, report *certificateRunReport) error {
	unfinished := 0
	for _, result := range report.Certificates {
		if result.Result == certificateFailed || result.Result == certificateNotTried || result.Result == certificateRefused {
			unfinished++
		}
	}
	if opts.JSON {
		if err := writeCertificatesJSON(w, report); err != nil {
			return err
		}
	} else {
		writeCertificateResults(w, report)
		if report.Mode == "preview" {
			fmt.Fprintln(w, "\nNothing was changed.")
		}
	}
	if len(report.Certificates) == 0 {
		return fmt.Errorf("no certificate matches the selection")
	}
	if unfinished > 0 {
		return fmt.Errorf("%d of %d certificates not finished", unfinished, len(report.Certificates))
	}
	return nil
}

func writeCertificateResults(w io.Writer, report *certificateRunReport) {
	for _, result := range report.Certificates {
		fmt.Fprintf(w, "%s  key %s  serial %s: %s\n", certificateSubject(result.ref), result.PublicKeySHA256, result.Serial, result.Result)
		if result.NewKeySHA256 != "" {
			fmt.Fprintf(w, "  new key %s\n", result.NewKeySHA256)
		}
		for _, endpoint := range result.Endpoints {
			line := fmt.Sprintf("  %-11s %s %s %s as %s", endpoint.GetState(), endpoint.GetRole(), endpoint.GetName(), endpoint.GetAddress(), endpoint.GetServerName())
			if !endpoint.GetExpected() {
				line += " (not expected here)"
			}
			if endpoint.GetDetail() != "" {
				line += ": " + endpoint.GetDetail()
			}
			fmt.Fprintln(w, line)
		}
		if result.Reason != "" {
			fmt.Fprintf(w, "  %s\n", result.Reason)
		}
	}
	writeUnmatchedKeys(w, report.UnmatchedKeys)
}

func writeUnmatchedKeys(w io.Writer, keys []string) {
	if len(keys) == 0 {
		return
	}
	fmt.Fprintf(w, "\nNo certificate held by Navigator has these public keys (%d):\n", len(keys))
	for _, key := range keys {
		fmt.Fprintln(w, "  "+key)
	}
}

func certificateSubject(ref *dnspb.CertificateRef) string {
	switch {
	case ref.GetKind() == "tls_bundle":
		return ref.GetSubject()
	case ref.GetTenantId() != "":
		return "certificate " + ref.GetSubject() + " of tenant " + ref.GetTenantId()
	}
	return "certificate " + ref.GetSubject()
}

func writeCertificatesJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}
