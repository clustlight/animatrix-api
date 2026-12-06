package media

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func TestMinIORemovesExactVersions(t *testing.T) {
	const key = "26-abm/s1_p1/video.mp4"
	var mu sync.Mutex
	var versions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("versioning"):
			io.WriteString(w, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
		case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
			io.WriteString(w, `<ListVersionsResult>
				<DeleteMarker><Key>`+key+`</Key><VersionId>marker</VersionId><IsLatest>true</IsLatest></DeleteMarker>
				<Version><Key>`+key+`</Key><VersionId>old</VersionId><IsLatest>false</IsLatest></Version>
				<Version><Key>`+key+`.bak</Key><VersionId>backup</VersionId><IsLatest>true</IsLatest></Version>
				</ListVersionsResult>`)
		case r.Method == http.MethodDelete && r.URL.Path == "/media/"+key:
			mu.Lock()
			versions = append(versions, r.URL.Query().Get("versionId"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected storage request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := minio.New(strings.TrimPrefix(server.URL, "http://"), &minio.Options{
		Creds:  credentials.NewStaticV4("test-key", "test-secret", ""),
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (MinIO{Client: client, Bucket: "media"}).Remove(context.Background(), []string{key}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if expected := []string{"old", "marker"}; !reflect.DeepEqual(versions, expected) {
		t.Fatalf("versions removed %v, want %v", versions, expected)
	}
}

func openMediaTestMinIO(t *testing.T) *minio.Client {
	t.Helper()
	endpoint := os.Getenv("ANIMATRIX_TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set ANIMATRIX_TEST_MINIO_ENDPOINT to a disposable MinIO endpoint")
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds: credentials.NewStaticV4(
			os.Getenv("ANIMATRIX_TEST_MINIO_ACCESS_KEY"), os.Getenv("ANIMATRIX_TEST_MINIO_SECRET_KEY"), "",
		),
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestMinIOPhysicalDeletion(t *testing.T) {
	client := openMediaTestMinIO(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	bucket := "media-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.EnableVersioning(ctx, bucket); err != nil {
		t.Fatal(err)
	}
	const key = "26-abm/s1_p1/video.mp4"
	put := func(key, contents string) {
		t.Helper()
		if _, err := client.PutObject(ctx, bucket, key, strings.NewReader(contents), int64(len(contents)), minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	put(key, "old")
	put(key, "latest")
	put(key+".bak", "keep")
	storage := MinIO{Client: client, Bucket: bucket}
	if err := storage.Remove(ctx, []string{key}); err != nil {
		t.Fatal(err)
	}
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true}) {
		if object.Err != nil || object.Key != key+".bak" {
			t.Fatalf("unexpected remaining key or version: %+v", object)
		}
	}
	if _, err := client.StatObject(ctx, bucket, key+".bak", minio.StatObjectOptions{}); err != nil {
		t.Fatalf("adjacent key was affected: %v", err)
	}
	put(key, "re-registered with the same ABM key")
	if _, err := client.StatObject(ctx, bucket, key, minio.StatObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Remove(ctx, []string{key, key + ".bak"}); err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveBucket(ctx, bucket); err != nil {
		t.Fatal(err)
	}
}
