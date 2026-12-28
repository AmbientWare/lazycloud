package lazycloud_test

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

func ExampleImage() {
	app := lazycloud.NewApp("media")

	app.Function("ffmpeg_version", func(ctx context.Context, _ lazycloud.None) (string, error) {
		version, err := exec.CommandContext(ctx, "ffmpeg", "-version").Output()
		return string(version), err
	}, lazycloud.FunctionOptions{Image: &lazycloud.Image{
		Commands: []string{"apt-get update && apt-get install -y ffmpeg"},
	}})

	lazycloud.Main(nil, app)
}

func ExampleSecret() {
	app := lazycloud.NewApp("mail")
	apiKey := lazycloud.Secret{Name: "MAIL_API_KEY"}

	app.Function("has_key", func(ctx context.Context, _ lazycloud.None) (bool, error) {
		return os.Getenv(apiKey.Name) != "", nil
	}, lazycloud.FunctionOptions{Secrets: []string{apiKey.Name}})

	lazycloud.Main(func(ctx context.Context) error {
		value, ok := os.LookupEnv(apiKey.Name)
		if !ok {
			return fmt.Errorf("set %s first", apiKey.Name)
		}
		return apiKey.Set(ctx, value)
	}, app)
}

func ExampleVolume() {
	app := lazycloud.NewApp("models")
	models := lazycloud.Volume{Name: "models", MountPath: "/models"}

	app.Function("model_size", func(ctx context.Context, _ lazycloud.None) (int64, error) {
		file, err := os.Stat("/models/weights.bin")
		if err != nil {
			return 0, err
		}
		return file.Size(), nil
	}, lazycloud.FunctionOptions{Volumes: []lazycloud.VolumeMount{models}})

	lazycloud.Main(func(ctx context.Context) error {
		if _, err := models.Create(ctx); err != nil {
			return err
		}
		return models.Files().Upload(ctx, "weights.bin", "weights.bin")
	}, app)
}

func ExampleCloudBucket() {
	app := lazycloud.NewApp("etl")
	bucket := lazycloud.CloudBucket{
		Name:      "my-data",
		MountPath: "/data",
		Region:    "us-east-1",
		AccessKey: "MY_DATA_ACCESS_KEY",
		SecretKey: "MY_DATA_SECRET_KEY",
	}

	app.Function("read_input", func(ctx context.Context, _ lazycloud.None) (string, error) {
		text, err := os.ReadFile("/data/input.txt")
		return string(text), err
	}, lazycloud.FunctionOptions{Volumes: []lazycloud.VolumeMount{bucket}})

	lazycloud.Main(nil, app)
}

func ExampleDisk() {
	app := lazycloud.NewApp("tools")

	// What is written to /disks/files outlasts a stop and a redeploy.
	app.Pod("files", lazycloud.PodOptions{
		Image:   &lazycloud.Image{PythonVersion: "3.12"},
		Command: []string{"python", "-m", "http.server", "8080", "-d", "/disks/files"},
		Ports:   map[string]int{"http": 8080},
		Disks:   []lazycloud.Disk{{Name: "files", Size: "20Gi"}},
	})

	lazycloud.Main(nil, app)
}

func ExampleMap() {
	ctx := context.Background()
	stock := lazycloud.Map[int]{Name: "stock"}

	if err := stock.Set(ctx, "tea", 12); err != nil {
		log.Fatal(err)
	}
	if err := stock.SetTTL(ctx, "milk", 3, time.Hour); err != nil {
		log.Fatal(err)
	}
	count, found, err := stock.Get(ctx, "tea")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(count, found)
}

func ExampleQueue() {
	ctx := context.Background()
	jobs := lazycloud.Queue[string]{Name: "jobs"}

	if err := jobs.Put(ctx, "resize a.png"); err != nil {
		log.Fatal(err)
	}
	job, found, err := jobs.Pop(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if found {
		fmt.Println(job)
	}
}

func ExamplePostgres() {
	app := lazycloud.NewApp("notes")
	db := lazycloud.Postgres{Name: "notes", Disk: "20Gi"}

	// Deploying creates the database if it is missing.
	app.Function("count_notes", func(ctx context.Context, _ lazycloud.None) (int, error) {
		url, err := db.URL()
		if err != nil {
			return 0, err
		}
		// The program imports the driver, such as github.com/jackc/pgx/v5/stdlib.
		connection, err := sql.Open("pgx", url)
		if err != nil {
			return 0, err
		}
		defer func() { _ = connection.Close() }()
		if _, err := connection.ExecContext(ctx, "create table if not exists notes (body text)"); err != nil {
			return 0, err
		}
		var count int
		err = connection.QueryRowContext(ctx, "select count(*) from notes").Scan(&count)
		return count, err
	}, lazycloud.FunctionOptions{Databases: []lazycloud.DatabaseUse{db}})

	lazycloud.Main(nil, app)
}

func ExampleValkey() {
	app := lazycloud.NewApp("hits")
	cache := lazycloud.Valkey{Name: "hits", Cache: true}

	app.Function("count_hit", func(ctx context.Context, _ lazycloud.None) (int, error) {
		url, err := cache.URL()
		if err != nil {
			return 0, err
		}
		output, err := exec.CommandContext(ctx, "redis-cli", "-u", url, "incr", "hits").Output()
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(string(output)))
	}, lazycloud.FunctionOptions{
		Image:     &lazycloud.Image{Commands: []string{"apt-get update && apt-get install -y redis-tools"}},
		Databases: []lazycloud.DatabaseUse{cache},
	})

	lazycloud.Main(nil, app)
}
