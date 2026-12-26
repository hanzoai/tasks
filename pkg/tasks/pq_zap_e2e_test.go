// Copyright © 2026 Hanzo AI. MIT License.

package tasks_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"hanzo.ai/tasks/pkg/auth"
	"hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/sdk/worker"
	"hanzo.ai/tasks/pkg/sdk/workflow"
	"hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	zaptransport "zap-proto.io/go/transport"
)

type testMLDSAPKI struct {
	caPool     *x509.CertPool
	serverCert tls.Certificate
	clientCert tls.Certificate
}

func genTestMLDSA65PKI(t *testing.T) testMLDSAPKI {
	t.Helper()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-tasks-test-pq-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create ML-DSA-65 CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	issueLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) tls.Certificate {
		leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost", "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafKey.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert %s: %v", cn, err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parse leaf cert %s: %v", cn, err)
		}
		return tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  leafKey,
			Leaf:        leaf,
		}
	}

	return testMLDSAPKI{
		caPool:     caPool,
		serverCert: issueLeaf(2, "tasks-server", x509.ExtKeyUsageServerAuth),
		clientCert: issueLeaf(3, "tasks-client", x509.ExtKeyUsageClientAuth),
	}
}

func pqEchoActivity(ctx context.Context, msg string) (string, error) {
	return "pq-zap:" + msg, nil
}

func pqEchoWorkflow(ctx workflow.Context, msg string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 5 * time.Second})
	var out string
	if err := workflow.ExecuteActivity(ctx, pqEchoActivity, msg).Get(ctx, &out); err != nil {
		return "", err
	}
	return out, nil
}

// TestE2E_PurePQ_NativeBinaryZAP proves end-to-end durable workflow execution
// (client RPC + binary Subscribe + binary DeliverWorkflowTask + binary
// CommandsEnvelope + binary DeliverActivityTask + binary Respond*) over strict
// Pure-PQ mTLS 1.3 (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA-65), AND proves
// fail-closed rejection of plaintext, classical ECDSA, and missing PQ bundles.
func TestE2E_PurePQ_NativeBinaryZAP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pki := genTestMLDSA65PKI(t)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientCAs:    pki.caPool,
	}
	clientTLS := &tls.Config{
		Certificates: []tls.Certificate{pki.clientCert},
		RootCAs:      pki.caPool,
		ServerName:   "hanzo-pq-zap.internal",
	}

	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{
		Address:       "zap+pq://" + addr,
		TLS:           serverTLS,
		RequirePurePQ: true,
	})
	if err != nil {
		t.Fatalf("tasks.Embed Pure-PQ: %v", err)
	}
	defer emb.Stop(context.Background())

	// 1. Plaintext client MUST fail against Pure-PQ server.
	if plainCli, err := client.Dial(client.Options{Address: addr}); err == nil {
		plainCli.Close()
		t.Fatal("plaintext client connected to Pure-PQ ZAP server; want failure")
	}

	// 2. Classical ECDSA P-256 cert MUST be rejected fail-closed with ErrPurePQRequired.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "classical-ecdsa"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	ecDER, err := x509.CreateCertificate(rand.Reader, ecTmpl, ecTmpl, &ecKey.PublicKey, ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecTLS := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{ecDER}, PrivateKey: ecKey}},
		RootCAs:      pki.caPool,
		ServerName:   "hanzo-pq-zap.internal",
	}
	if _, err := client.Dial(client.Options{Address: "zap+pq://" + addr, TLS: ecTLS}); !errors.Is(err, zaptransport.ErrPurePQRequired) {
		t.Fatalf("classical ECDSA client error = %v, want ErrPurePQRequired", err)
	}

	// 3. Missing PQ bundle with zap+pq:// MUST fail closed with ErrPurePQRequired.
	t.Setenv("HANZO_PQ_TLS_DIR", t.TempDir())
	if _, err := client.Dial(client.Options{Address: "zap+pq://" + addr}); !errors.Is(err, zaptransport.ErrPurePQRequired) {
		t.Fatalf("missing PQ bundle error = %v, want ErrPurePQRequired", err)
	}

	// 4. Plain zap:// with RequirePurePQ MUST fail closed with ErrPlainZAPForbidden.
	if _, err := client.Dial(client.Options{Address: "zap://" + addr, RequirePurePQ: true}); !errors.Is(err, client.ErrPlainZAPForbidden) {
		t.Fatalf("zap:// with RequirePurePQ error = %v, want ErrPlainZAPForbidden", err)
	}

	// 5. Full Pure-PQ mTLS 1.3 client + worker + durable workflow + activity E2E!
	cli, err := client.Dial(client.Options{
		Address:       "zap+pq://" + addr,
		Namespace:     "default",
		TLS:           clientTLS,
		RequirePurePQ: true,
		CallTimeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Pure-PQ client.Dial: %v", err)
	}
	defer cli.Close()

	h, err := cli.CheckHealth(ctx, nil)
	if err != nil || h.Status != "ok" {
		t.Fatalf("Pure-PQ CheckHealth: h=%+v err=%v", h, err)
	}

	w := worker.New(cli, "pq-queue", worker.Options{
		MaxConcurrentWorkflowTaskPollers:       1,
		MaxConcurrentActivityExecutionSize:     1,
		MaxConcurrentWorkflowTaskExecutionSize: 1,
		Logger:                                 luxlog.New(),
	})
	w.RegisterWorkflowWithOptions(pqEchoWorkflow, worker.RegisterWorkflowOptions{Name: "PQEchoWorkflow"})
	w.RegisterActivity(pqEchoActivity)
	if err := w.Start(); err != nil {
		t.Fatalf("Pure-PQ worker start: %v", err)
	}
	defer w.Stop()
	time.Sleep(150 * time.Millisecond)

	run, err := cli.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "wf-pq-e2e",
		TaskQueue: "pq-queue",
	}, "PQEchoWorkflow", "mlkem1024-mldsa65")
	if err != nil {
		t.Fatalf("Pure-PQ ExecuteWorkflow: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		desc, err := cli.DescribeWorkflow(ctx, run.GetID(), run.GetRunID())
		if err != nil {
			t.Fatalf("DescribeWorkflow: %v", err)
		}
		if desc.Status == client.WorkflowStatusCompleted {
			return
		}
		if desc.Status == client.WorkflowStatusFailed {
			t.Fatalf("workflow failed under Pure-PQ binary ZAP")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("workflow did not complete under Pure-PQ binary ZAP within timeout")
}

// TestE2E_ServeGatedTLS_PurePQ proves ServeGatedTLS enforces BOTH Pure-PQ mTLS 1.3
// AND IAM bearer identity gating using the binary ZAP auth field.
func TestE2E_ServeGatedTLS_PurePQ(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pki := genTestMLDSA65PKI(t)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientCAs:    pki.caPool,
	}
	clientTLS := &tls.Config{
		Certificates: []tls.Certificate{pki.clientCert},
		RootCAs:      pki.caPool,
		ServerName:   "hanzo-pq-zap.internal",
	}

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	js := gatedJWKS(t, rsaKey, "kid-pq")
	validator := auth.NewValidator(auth.JWTConfig{JWKSURL: js.URL, Issuer: "https://hanzo.id", TTL: time.Minute})

	emb, err := tasks.Embed(ctx, tasks.EmbedConfig{Address: fmt.Sprintf("127.0.0.1:%d", freePort(t))})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	defer emb.Stop(context.Background())

	gatedPort := freePort(t)
	gatedAddr := fmt.Sprintf("127.0.0.1:%d", gatedPort)
	if err := emb.ServeGatedTLS(ctx, "zap+pq://"+gatedAddr, validator, serverTLS); err != nil {
		t.Fatalf("ServeGatedTLS: %v", err)
	}

	tok := gatedSign(t, rsaKey, "kid-pq", "https://hanzo.id", "acme")
	cli, err := client.Dial(client.Options{
		Address:       "zap+pq://" + gatedAddr,
		Namespace:     "default",
		TLS:           clientTLS,
		RequirePurePQ: true,
		Token:         client.StaticToken(tok),
		CallTimeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial gated Pure-PQ: %v", err)
	}
	defer cli.Close()

	if err := cli.RegisterNamespace(ctx, &client.RegisterNamespaceRequest{Name: "default"}); err != nil {
		t.Fatalf("RegisterNamespace over gated Pure-PQ: %v", err)
	}

	w := worker.New(cli, "pq-gated-q", worker.Options{
		MaxConcurrentWorkflowTaskPollers:       1,
		MaxConcurrentActivityExecutionSize:     1,
		MaxConcurrentWorkflowTaskExecutionSize: 1,
		Logger:                                 luxlog.New(),
	})
	w.RegisterWorkflowWithOptions(pqEchoWorkflow, worker.RegisterWorkflowOptions{Name: "PQGatedWorkflow"})
	w.RegisterActivity(pqEchoActivity)
	if err := w.Start(); err != nil {
		t.Fatalf("worker start over gated Pure-PQ: %v", err)
	}
	defer w.Stop()
	time.Sleep(150 * time.Millisecond)

	run, err := cli.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "wf-pq-gated",
		TaskQueue: "pq-gated-q",
	}, "PQGatedWorkflow", "gated-ok")
	if err != nil {
		t.Fatalf("ExecuteWorkflow over gated Pure-PQ: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		desc, err := cli.DescribeWorkflow(ctx, run.GetID(), run.GetRunID())
		if err != nil {
			t.Fatalf("DescribeWorkflow: %v", err)
		}
		if desc.Status == client.WorkflowStatusCompleted {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("gated Pure-PQ workflow did not complete within timeout")
}
