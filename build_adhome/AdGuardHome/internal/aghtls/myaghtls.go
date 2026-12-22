package aghtls

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/AdguardTeam/golibs/errors"
	"go.step.sm/crypto/keyutil"
	"go.step.sm/crypto/x509util"
	"golang.org/x/net/publicsuffix"
)

type aghaTLSOpt struct {
	bindHosts []string
	interCert *x509.Certificate
	interKey  crypto.PrivateKey
	rootCert  *x509.Certificate
	rootKey   crypto.PrivateKey
	certs     map[string]*tls.Certificate
}

func (mgr *DefaultManager) myOnGetCertificate(
	chi *tls.ClientHelloInfo) (cert *tls.Certificate, err error,
) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if !mgr.extTLSConf.Enabled || mgr.tlsConf == nil {
		return nil, nil
	}

	if mgr.rootCert.IsCA {
		serverName := chi.ServerName
		var key string
		if serverName == mgr.extTLSConf.ServerName {
			key = "AdGuardHome"
		} else {
			eTLD, ok := publicsuffix.PublicSuffix(serverName)
			if ok {
				eTLD, _ = publicsuffix.EffectiveTLDPlusOne(serverName)
			}
			key = eTLD
		}
		certificate, ok := mgr.certs[key]
		if ok && !certificate.Leaf.NotAfter.Before(time.Now().UTC().Add(time.Hour*24)) {
			if key == "AdGuardHome" {
				mgr.tlsCert = certificate
			}
			return certificate, nil
		}
		var sans []string
		if key == "AdGuardHome" {
			sans = append(sans, mgr.extTLSConf.ServerName)
			sans = append(sans, mgr.bindHosts...)
		} else {
			_, tail, found := strings.Cut(serverName, ".")
			for ; found && len(tail) > len(key); _, tail, found = strings.Cut(tail, ".") {
				sans = append(sans, "*."+tail)
				sans = append(sans, tail)
			}
			sans = append(sans, "*."+key)
			sans = append(sans, key)
		}
		cert, err = mgr.generateServerCert(key, sans)
		if err != nil {
			return nil, err
		}
		mgr.certs[key] = cert
		if key == serverName {
			mgr.tlsCert = cert
		}
		return cert, err
	}

	return mgr.tlsCert, nil
}

func (mgr *DefaultManager) generateServerCert(key string, sans []string) (*tls.Certificate, error) {
	if mgr.interCert == nil || mgr.interCert.NotAfter.Before(time.Now().UTC().Add(time.Hour*24*10)) {
		mgr.interCert, mgr.interKey, _ = generateIntermediate(strings.ReplaceAll(mgr.rootCert.Subject.CommonName, "Root", "Intermediate"), mgr.rootCert, mgr.rootKey.(crypto.Signer), time.Hour*24*40)
	}
	template, leafKey, err := newCert(key, x509util.DefaultLeafTemplate, sans, time.Hour*24*9)
	if err != nil {
		return nil, err
	}
	leafCert, err := x509util.CreateCertificate(template, mgr.interCert, leafKey.Public(), mgr.interKey.(crypto.Signer))
	if err != nil {
		return nil, err
	}
	tlsCert := &tls.Certificate{
		Certificate: [][]byte{leafCert.Raw, mgr.interCert.Raw},
		PrivateKey:  leafKey,
		Leaf:        leafCert,
	}
	return tlsCert, nil
}

func generateIntermediate(commonName string, rootCrt *x509.Certificate, rootKey crypto.Signer, lifetime time.Duration) (*x509.Certificate, crypto.Signer, error) {
	template, signer, err := newCert(commonName, x509util.DefaultIntermediateTemplate, []string{}, lifetime)
	if err != nil {
		return nil, nil, err
	}
	intermediate, err := x509util.CreateCertificate(template, rootCrt, signer.Public(), rootKey)
	if err != nil {
		return nil, nil, err
	}
	return intermediate, signer, nil
}

func newCert(commonName, templateName string, sans []string, lifetime time.Duration) (cert *x509.Certificate, signer crypto.Signer, err error) {
	signer, err = keyutil.GenerateDefaultSigner()
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509util.CreateCertificateRequest(commonName, sans, signer)
	if err != nil {
		return nil, nil, err
	}
	template, err := x509util.NewCertificate(csr, x509util.WithTemplate(templateName, x509util.CreateTemplateData(commonName, sans)))
	if err != nil {
		return nil, nil, err
	}
	cert = template.GetCertificate()
	cert.NotBefore = time.Now().UTC().Add(-time.Hour * 24)
	cert.NotAfter = cert.NotBefore.Add(lifetime)
	return cert, signer, nil
}

func myValidateCertificates(
	ctx context.Context,
	logger *slog.Logger,
	tlsManager Manager,
	status *TLSConfigStatus,
	certChain []byte,
	pkey []byte,
	serverName string,
) (err error) {
	// Check only the public certificate separately from the key.
	if len(certChain) > 0 {
		var ok bool
		ok, err = myValidateCertificate(
			ctx,
			logger,
			tlsManager,
			status,
			certChain,
			serverName,
		)
		if !ok {
			// Don't wrap the error, since it's informative enough as is.
			return err
		}
	}

	// Validate the private key by parsing it.
	if len(pkey) > 0 {
		var keyErr error
		status.KeyType, keyErr = myValidatePKey(tlsManager, pkey)
		if keyErr != nil {
			// Don't wrap the error, since it's informative enough as is.
			return keyErr
		}

		// Set status.ValidKey to true to signal the frontend that the
		// key is valid.
		status.ValidKey = true
	}

	// If both are set, validate together.
	if len(certChain) > 0 && len(pkey) > 0 {
		_, pairErr := tls.X509KeyPair(certChain, pkey)
		if pairErr != nil {
			return fmt.Errorf("certificate-key pair: %w", pairErr)
		}

		status.ValidPair = true
	}

	return err
}

func myValidateCertificate(
	ctx context.Context,
	logger *slog.Logger,
	tlsManager Manager,
	status *TLSConfigStatus,
	certChain []byte,
	serverName string,
) (ok bool, err error) {
	// parseErr is a non-critical parse warning.
	var parseErr error
	var certs []*x509.Certificate

	// Set status.ValidCert to true to signal the frontend that the
	// certificate opens successfully and certificate chain is valid.
	certs, status.ValidCert, parseErr = parseCertChain(ctx, logger, certChain)
	if !status.ValidCert {
		// Don't wrap the error, since it's informative enough as is.
		return false, parseErr
	}

	mainCert := certs[0]
	status.Subject = mainCert.Subject.String()
	status.Issuer = mainCert.Issuer.String()
	status.NotAfter = mainCert.NotAfter
	status.NotBefore = mainCert.NotBefore
	status.DNSNames = mainCert.DNSNames

	if mainCert.IsCA {
		status.ValidChain = true
		tlsManager.(*DefaultManager).rootCert = mainCert
		return true, nil
	}

	err = validateCertChain(ctx, logger, tlsManager.RootCAs(), certs, serverName)
	if err != nil {
		// Let self-signed certs through and don't return this error to set
		// its message into the status.WarningValidation afterwards.
		return true, err
	}

	status.ValidChain = true

	// Propagate the non-critical parse warning.
	return true, parseErr
}

func myValidatePKey(tlsManager Manager, pkey []byte) (keyType string, err error) {
	var key *pem.Block

	// Go through all pem blocks, but take first valid pem block and drop the
	// rest.
	for decoded, pemblock := pem.Decode([]byte(pkey)); decoded != nil; {
		if decoded.Type == "PRIVATE KEY" || strings.HasSuffix(decoded.Type, " PRIVATE KEY") {
			key = decoded

			break
		}

		decoded, pemblock = pem.Decode(pemblock)
	}

	if key == nil {
		return "", errors.Error("no valid keys were found")
	}

	rootKey, keyType, err := parsePrivateKey(key.Bytes)
	if err != nil {
		return "", fmt.Errorf("parsing private key: %w", err)
	}

	if keyType == keyTypeED25519 {
		return "", errors.Error(
			"ED25519 keys are not supported by browsers; " +
				"did you mean to use X25519 for key exchange?",
		)
	}

	if tlsManager.(*DefaultManager).rootCert.IsCA {
		tlsManager.(*DefaultManager).rootKey = rootKey
	}

	return keyType, nil
}

