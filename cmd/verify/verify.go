// Package verify contains the command restoring a dump into a temporary CNPG Cluster and comparing its tables with
// the hashes taken from the source when the dump was made (backup parameter table_hashes).
package verify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	pgbackup "github.com/odit-services/cnpg-plugin-pgdump/internal/backup"
	"github.com/odit-services/cnpg-plugin-pgdump/internal/config"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
)

const namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

type options struct {
	s3            config.BackupConfig
	key           string
	workDir       string
	sourceCluster string
	storageSize   string
	timeout       time.Duration
	keep          bool
}

func New() *cobra.Command {
	var o options
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Restore a dump into a temporary CNPG Cluster and compare its tables with the source hashes",
		Long: "Downloads <key>, creates a 1-instance Cluster with the image of --source-cluster (owned by the Job " +
			"of the pod when JOB_NAME and JOB_UID are set, so that the Job TTL deletes it) and restores the dump " +
			"into it. When <key>" + pgbackup.TablesSuffix + " exists (backup parameter table_hashes), it also " +
			"compares the row count and hash of every table. " +
			"S3 credentials are read from AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), o)
		},
	}
	cmd.Flags().StringVar(&o.s3.EndpointURL, "endpoint", "", "S3 endpoint URL")
	cmd.Flags().StringVar(&o.s3.Region, "region", config.DefaultRegion, "S3 region")
	cmd.Flags().StringVar(&o.s3.Bucket, "bucket", "", "S3 bucket")
	cmd.Flags().StringVar(&o.key, "key", "", "object key of the dump")
	cmd.Flags().StringVar(&o.workDir, "workdir", os.TempDir(), "folder for the downloaded dump")
	cmd.Flags().StringVar(&o.sourceCluster, "source-cluster", "", "Cluster of the dump: its image is used")
	cmd.Flags().StringVar(&o.storageSize, "storage-size", "10Gi", "storage of the temporary Cluster")
	cmd.Flags().DurationVar(&o.timeout, "timeout", 10*time.Minute, "maximum wait for the temporary Cluster")
	cmd.Flags().BoolVar(&o.keep, "keep", false, "do not delete the temporary Cluster at the end")
	for _, flag := range []string{"bucket", "key", "source-cluster"} {
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}

func run(ctx context.Context, o options) error {
	want, dumpPath, err := download(ctx, o)
	if err != nil {
		return err
	}
	kube, namespace, err := kubeClient()
	if err != nil {
		return err
	}

	var source cnpgv1.Cluster
	if err := kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: o.sourceCluster}, &source); err != nil {
		return err
	}
	cluster := temporaryCluster(namespace, source.Status.Image, o.storageSize)
	if err := kube.Create(ctx, cluster); err != nil {
		return err
	}
	fmt.Printf("temporary cluster %s created\n", cluster.Name)
	if !o.keep {
		defer func() { _ = kube.Delete(context.Background(), cluster) }()
	}
	if err := waitReady(ctx, kube, cluster, o.timeout); err != nil {
		return err
	}

	var secret corev1.Secret
	key := client.ObjectKey{Namespace: namespace, Name: cluster.Name + "-superuser"}
	if err := kube.Get(ctx, key, &secret); err != nil {
		return err
	}
	host, password := cluster.Name+"-rw", string(secret.Data["password"])
	dsn := func(database string) string {
		return fmt.Sprintf("host=%s user=postgres password='%s' dbname=%s sslmode=require", host,
			strings.ReplaceAll(password, "'", `\'`), database)
	}
	if err := execSQL(ctx, dsn("postgres"), "CREATE DATABASE verify"); err != nil {
		return err
	}
	restore := exec.CommandContext(ctx, "pg_restore", "-h", host, "-U", "postgres", "-d", "verify",
		"--no-owner", "--no-acl", "--exit-on-error", dumpPath)
	restore.Env = append(os.Environ(), "PGPASSWORD="+password)
	if output, err := restore.CombinedOutput(); err != nil {
		return fmt.Errorf("pg_restore: %w: %s", err, strings.TrimSpace(string(output)))
	}

	if want == nil {
		fmt.Printf("OK: dump restored (no %s: table comparison skipped)\n", pgbackup.TablesKey(o.key))
		return nil
	}
	got, err := hashTables(ctx, dsn("verify"))
	if err != nil {
		return err
	}
	if diffs := pgbackup.CompareTableHashes(want.Tables, got); len(diffs) > 0 {
		return fmt.Errorf("restored dump differs from database %s:\n%s", want.Database, strings.Join(diffs, "\n"))
	}
	fmt.Printf("OK: %d tables of database %s identical to the source\n", len(got), want.Database)
	return nil
}

// download fetches the dump and, when the backup has them, its table hashes (nil otherwise), checking the sha256
// of both objects.
func download(ctx context.Context, o options) (*pgbackup.TablesFile, string, error) {
	uploader, err := pgbackup.NewS3Uploader(ctx, o.s3)
	if err != nil {
		return nil, "", err
	}
	dumpPath, tablesPath := filepath.Join(o.workDir, "verify.dump"), filepath.Join(o.workDir, "verify.tables.json")
	if _, err := uploader.Download(ctx, o.key, dumpPath); err != nil {
		return nil, "", err
	}
	var notFound *s3types.NotFound
	if _, err := uploader.Download(ctx, pgbackup.TablesKey(o.key), tablesPath); errors.As(err, &notFound) {
		return nil, dumpPath, nil
	} else if err != nil {
		return nil, "", err
	}
	body, err := os.ReadFile(tablesPath)
	if err != nil {
		return nil, "", err
	}
	var tables pgbackup.TablesFile
	if err := json.Unmarshal(body, &tables); err != nil {
		return nil, "", fmt.Errorf("parse %s: %w", pgbackup.TablesKey(o.key), err)
	}
	return &tables, dumpPath, nil
}

func kubeClient() (client.Client, string, error) {
	cfg, err := ctrlconfig.GetConfig()
	if err != nil {
		return nil, "", err
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, "", err
	}
	if err := cnpgv1.AddToScheme(scheme); err != nil {
		return nil, "", err
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, "", err
	}
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		body, err := os.ReadFile(namespaceFile)
		if err != nil {
			return nil, "", fmt.Errorf("POD_NAMESPACE not set: %w", err)
		}
		namespace = strings.TrimSpace(string(body))
	}
	return kube, namespace, nil
}

// temporaryCluster is a 1-instance Cluster with the image of the source. When the pod belongs to a Job (JOB_NAME
// and JOB_UID from the downward API), the Job owns it: deleting the Job (ttlSecondsAfterFinished) deletes it.
func temporaryCluster(namespace, image, storageSize string) *cnpgv1.Cluster {
	cluster := &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "pgdump-verify-",
			Namespace:    namespace,
			Labels:       map[string]string{"app.kubernetes.io/managed-by": "cnpg-plugin-pgdump-verify"},
		},
		Spec: cnpgv1.ClusterSpec{
			Instances:             1,
			ImageName:             image,
			EnableSuperuserAccess: ptr.To(true),
			StorageConfiguration:  cnpgv1.StorageConfiguration{Size: storageSize},
		},
	}
	if name, uid := os.Getenv("JOB_NAME"), os.Getenv("JOB_UID"); name != "" && uid != "" {
		cluster.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "Job", Name: name, UID: types.UID(uid),
		}}
	}
	return cluster
}

func waitReady(ctx context.Context, kube client.Client, cluster *cnpgv1.Cluster, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := kube.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
			return err
		}
		if meta.IsStatusConditionTrue(cluster.Status.Conditions, string(cnpgv1.ConditionClusterReady)) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cluster %s not ready after %s: %s", cluster.Name, timeout, cluster.Status.Phase)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func execSQL(ctx context.Context, dsn, statement string) error {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, statement)
	return err
}

func hashTables(ctx context.Context, dsn string) (map[string]pgbackup.TableHash, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return pgbackup.ComputeTableHashes(ctx, tx)
}
