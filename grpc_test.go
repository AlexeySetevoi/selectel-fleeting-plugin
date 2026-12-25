package selectel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"gitlab.com/gitlab-org/fleeting/fleeting"
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/AlexeySetevoi/selectel-fleeting-plugin/internal/selectelapi"
)

// envServePlugin — тестовый бинарник запущен как плагин, см. TestPartialSuccessOverGRPC.
const envServePlugin = "SELECTEL_TEST_SERVE_PLUGIN"

func TestMain(m *testing.M) {
	if os.Getenv(envServePlugin) != "" {
		servePlugin()
		return
	}
	os.Exit(m.Run())
}

// servePlugin — настоящий плагин с облаком в памяти: первый сервер создаётся,
// остальным не хватает квоты; сервер broken не удаляется.
func servePlugin() {
	fake := newFake()
	fake.deleteErr = map[string]error{"broken": errors.New("internal error")}
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		if len(fake.created) > 1 {
			return errors.New("quota exceeded")
		}
		return nil
	}
	newCloud = func(context.Context, selectelapi.Auth) (selectelapi.Cloud, error) { return fake, nil }

	plugin.Serve(&InstanceGroup{})
}

// gRPC-слой fleeting теряет ответ, если вместе с ним вернулась ошибка. Раннер
// обязан узнать о частичном успехе, иначе закажет оплаченные серверы повторно.
func TestPartialSuccessOverGRPC(t *testing.T) {
	clearEnv(t)
	t.Setenv(envServePlugin, "1")

	passwordFile := t.TempDir() + "/password"
	if err := os.WriteFile(passwordFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{
		"name": "runner", "account_id": "1", "project_id": "p", "username": "u", "password_file": passwordFile,
		"region": "ru-9", "availability_zone": "ru-9a", "flavor": "SL1.2-4096", "image_id": "image-1",
		"disk_size_gb": 30, "network_id": "net-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	runner, err := fleeting.RunPlugin(self, config)
	if err != nil {
		t.Fatalf("RunPlugin() = %v", err)
	}
	defer runner.Kill()

	group := runner.InstanceGroup()
	if _, err := group.Init(context.Background(), nil, provider.Settings{}); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	if succeeded, err := group.Increase(context.Background(), 3); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v, want 1", succeeded, err)
	}
	if deleted, err := group.Decrease(context.Background(), []string{"id-1", "broken"}); err != nil || !slices.Equal(deleted, []string{"id-1"}) {
		t.Fatalf("Decrease() = %v, %v, want [id-1]", deleted, err)
	}
}
