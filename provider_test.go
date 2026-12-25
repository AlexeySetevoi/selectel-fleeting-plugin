package selectel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/AlexeySetevoi/selectel-fleeting-plugin/internal/selectelapi"
)

// fakeCloud — selectelapi.Cloud в памяти. create решает судьбу запроса сразу
// (квота, права). Принятый сервер остаётся в BUILD до finish, fault решает, чем
// он тогда станет: ACTIVE ("") или ERROR с этим сообщением. Все запросы на
// создание и удаление записываются.
type fakeCloud struct {
	mu sync.Mutex

	instances []selectelapi.Instance
	create    func(req selectelapi.CreateInstanceRequest) error
	fault     func(req selectelapi.CreateInstanceRequest) string
	deleteErr map[string]error
	// сколько длится одно удаление
	deleteTakes time.Duration
	listErr     error
	images      map[string]string
	// зоны, где образа по имени нет
	imageMissingIn map[string]bool
	flavors        map[string]string
	external       string

	orphans    int
	orphansErr error

	faults        map[string]string
	created       []selectelapi.CreateInstanceRequest
	deleted       []string
	orphanChecks  []time.Time
	customFlavors []string
	keypairs      map[string]string
}

// finish доводит серверы до ACTIVE или ERROR и показывает исход плагину через
// Update, как это сделал бы раннер.
func (f *fakeCloud) finish(t *testing.T, g *InstanceGroup) {
	t.Helper()

	f.mu.Lock()
	for i := range f.instances {
		if f.instances[i].Status != selectelapi.StatusBuild {
			continue
		}
		// fault сервера сохранён при создании, но до ERROR Nova его не отдаёт
		f.instances[i].Fault = f.faults[f.instances[i].ID]
		f.instances[i].Status = selectelapi.StatusActive
		if f.instances[i].Fault != "" {
			f.instances[i].Status = selectelapi.StatusError
		}
	}
	f.mu.Unlock()

	updateGroup(t, g)
}

// updateGroup — Update, который обязан пройти; возвращает состояния серверов.
func updateGroup(t *testing.T, g *InstanceGroup) map[string]provider.State {
	t.Helper()

	got := map[string]provider.State{}
	if err := g.Update(context.Background(), func(id string, state provider.State) { got[id] = state }); err != nil {
		t.Fatalf("Update() = %v", err)
	}
	return got
}

func (f *fakeCloud) ListInstances(_ context.Context, _ string) ([]selectelapi.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.instances), f.listErr
}

func (f *fakeCloud) GetInstance(_ context.Context, id string) (*selectelapi.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, instance := range f.instances {
		if instance.ID == id {
			return &instance, nil
		}
	}
	return nil, fmt.Errorf("server %s not found", id)
}

func (f *fakeCloud) CreateInstance(_ context.Context, req selectelapi.CreateInstanceRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, req)
	if f.create != nil {
		if err := f.create(req); err != nil {
			return "", err
		}
	}

	// как в облаке: принятый запрос сразу даёт сервер в BUILD
	instance := selectelapi.Instance{
		ID:       fmt.Sprintf("id-%d", len(f.created)),
		Name:     req.Name,
		Status:   selectelapi.StatusBuild,
		Metadata: req.Metadata,
	}
	f.instances = append(f.instances, instance)

	if f.fault != nil {
		if f.faults == nil {
			f.faults = map[string]string{}
		}
		f.faults[instance.ID] = f.fault(req)
	}
	return instance.ID, nil
}

func (f *fakeCloud) DeleteInstance(_ context.Context, id, _ string) error {
	time.Sleep(f.deleteTakes)

	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.deleteErr[id]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeCloud) CleanupOrphans(_ context.Context, _ string, before time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.orphanChecks = append(f.orphanChecks, before)
	return f.orphans, f.orphansErr
}

func (f *fakeCloud) LatestImageByName(_ context.Context, name, zone string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	id, ok := f.images[name]
	if !ok || f.imageMissingIn[zone] {
		return "", fmt.Errorf("image %s not found", name)
	}
	return id, nil
}

func (f *fakeCloud) FlavorID(_ context.Context, name string) (string, error) {
	id, ok := f.flavors[name]
	if !ok {
		return "", fmt.Errorf("flavor %s not found", name)
	}
	return id, nil
}

func (f *fakeCloud) CustomFlavor(_ context.Context, vcpus, ramMB int) (string, error) {
	id := fmt.Sprintf("custom-%d-%d", vcpus, ramMB)
	f.customFlavors = append(f.customFlavors, id)
	return id, nil
}

func (f *fakeCloud) ExternalNetworkID(context.Context) (string, error) {
	if f.external == "" {
		return "", errors.New("no external network")
	}
	return f.external, nil
}

func (f *fakeCloud) CreateKeypair(_ context.Context, name, publicKey string) error {
	if f.keypairs == nil {
		f.keypairs = map[string]string{}
	}
	f.keypairs[name] = publicKey
	return nil
}

func (f *fakeCloud) DeleteKeypair(_ context.Context, name string) error {
	delete(f.keypairs, name)
	return nil
}

func validGroup() *InstanceGroup {
	return &InstanceGroup{
		Name:             "runner",
		AccountID:        "123456",
		ProjectID:        "project-1",
		Username:         "fleeting",
		Region:           "ru-9",
		AvailabilityZone: "ru-9a",
		Flavor:           "SL1.2-4096",
		ImageID:          "image-1",
		DiskSizeGB:       30,
		NetworkID:        "net-1",
		password:         "secret",
	}
}

func newFake() *fakeCloud {
	return &fakeCloud{flavors: map[string]string{
		"SL1.2-4096": "flavor-sl1",
		"SL1.4-8192": "flavor-sl1-big",
	}}
}

// clearEnv — чтобы RC-файл, загруженный в шелл разработчика, не попал в тесты.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, env := range []string{envAuthURL, envAccountID, envProjectID, envUsername, envPassword, envRegion} {
		t.Setenv(env, "")
	}
}

func stubCloud(t *testing.T, fake *fakeCloud) *selectelapi.Auth {
	t.Helper()
	clearEnv(t)

	var auth selectelapi.Auth
	orig := newCloud
	newCloud = func(_ context.Context, a selectelapi.Auth) (selectelapi.Cloud, error) {
		auth = a
		return fake, nil
	}
	t.Cleanup(func() { newCloud = orig })
	return &auth
}

// initGroup прогоняет настоящий Init с подменённым клиентом.
func initGroup(t *testing.T, g *InstanceGroup, fake *fakeCloud, settings provider.Settings) {
	t.Helper()

	stubCloud(t, fake)
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), settings); err != nil {
		t.Fatalf("Init() = %v", err)
	}
}

// initGroupWithLogs — initGroup, отдающий лог плагина.
func initGroupWithLogs(t *testing.T, g *InstanceGroup, fake *fakeCloud) *bytes.Buffer {
	t.Helper()

	stubCloud(t, fake)
	var logs bytes.Buffer
	if _, err := g.Init(context.Background(), hclog.New(&hclog.LoggerOptions{Output: &logs}), provider.Settings{}); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	return &logs
}

func TestInitProviderInfo(t *testing.T) {
	g := validGroup()
	auth := stubCloud(t, newFake())

	info, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err != nil {
		t.Fatalf("Init() = %v", err)
	}
	if info.ID != "selectel/project-1/ru-9/runner" {
		t.Fatalf("ProviderInfo.ID = %q", info.ID)
	}
	// раннер пишет их в лог при старте — по ним видно, какая сборка плагина стоит
	if info.Version == "" || info.BuildInfo == "" {
		t.Fatalf("ProviderInfo version = %q, build info = %q, want both set", info.Version, info.BuildInfo)
	}

	want := selectelapi.Auth{
		AuthURL:   defaultAuthURL,
		AccountID: "123456",
		Username:  "fleeting",
		Password:  "secret",
		ProjectID: "project-1",
		Region:    "ru-9",
	}
	if *auth != want {
		t.Fatalf("auth = %+v, want %+v", *auth, want)
	}
}

// Переменные из RC-файла Selectel важнее конфига.
func TestInitCredentialsFromEnv(t *testing.T) {
	g := validGroup()
	g.password = ""
	g.PasswordFile = "/nonexistent/password"
	auth := stubCloud(t, newFake())

	t.Setenv(envAuthURL, "https://example.test/identity/v3")
	t.Setenv(envAccountID, "999")
	t.Setenv(envProjectID, "project-env")
	t.Setenv(envUsername, "env-user")
	t.Setenv(envPassword, "env-secret")
	t.Setenv(envRegion, "ru-7")

	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatalf("Init() = %v", err)
	}

	want := selectelapi.Auth{
		AuthURL:   "https://example.test/identity/v3",
		AccountID: "999",
		Username:  "env-user",
		Password:  "env-secret",
		ProjectID: "project-env",
		Region:    "ru-7",
	}
	if *auth != want {
		t.Fatalf("auth = %+v, want %+v", *auth, want)
	}
}

func TestInitPasswordFile(t *testing.T) {
	file := t.TempDir() + "/password"
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	g := validGroup()
	g.password = ""
	g.PasswordFile = file
	auth := stubCloud(t, newFake())

	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	if auth.Password != "from-file" {
		t.Fatalf("password = %q, want the trimmed file content", auth.Password)
	}
}

func TestUpdateFiltersByMetadata(t *testing.T) {
	fake := newFake()
	fake.instances = []selectelapi.Instance{
		{ID: "a", Status: selectelapi.StatusActive, Metadata: map[string]string{metadataGroup: "runner"}},
		{ID: "b", Status: selectelapi.StatusBuild, Metadata: map[string]string{metadataGroup: "runner"}},
		// префикс имени совпал, но группа другая (runner-x-...)
		{ID: "c", Status: selectelapi.StatusActive, Metadata: map[string]string{metadataGroup: "runner-x"}},
		// имя похоже, но metadata нет — не наш
		{ID: "d", Name: "runner-aaaa1111", Status: selectelapi.StatusActive},
		{ID: "e", Status: "SOMETHING_NEW", Metadata: map[string]string{metadataGroup: "runner"}},
		{ID: "f", Status: selectelapi.StatusExpired, Metadata: map[string]string{metadataGroup: "runner"}},
	}

	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	got := map[string]provider.State{}
	if err := g.Update(context.Background(), func(instance string, state provider.State) {
		got[instance] = state
	}); err != nil {
		t.Fatalf("Update() = %v", err)
	}

	want := map[string]provider.State{
		"a": provider.StateRunning,
		"b": provider.StateCreating,
		// незнакомый статус остаётся в учёте
		"e": provider.StateCreating,
		// сломанный удаляем сами
		"f": provider.StateDeleting,
	}
	if len(got) != len(want) {
		t.Fatalf("Update() reported %v, want %v", got, want)
	}
	for id, state := range want {
		if got[id] != state {
			t.Fatalf("Update() state[%s] = %q, want %q", id, got[id], state)
		}
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "f" {
		t.Fatalf("deleted = %v, want [f]", fake.deleted)
	}
}

// Сломанный сервер Update удаляет сам и повторяет не чаще brokenDeleteRetry,
// пока Nova его не уберёт; ошибка удаления Update не валит.
func TestUpdateDeletesBrokenInstances(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	fake := newFake()
	fake.instances = []selectelapi.Instance{
		{ID: "err", Status: selectelapi.StatusError, Metadata: map[string]string{metadataGroup: "runner"}},
		{ID: "fail", Status: selectelapi.StatusShutoff, Metadata: map[string]string{metadataGroup: "runner"}},
		{ID: "ok", Status: selectelapi.StatusActive, Metadata: map[string]string{metadataGroup: "runner"}},
	}
	fake.deleteErr = map[string]error{"fail": errors.New("internal error")}

	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	update := func() map[string]provider.State {
		t.Helper()
		return updateGroup(t, g)
	}

	got := update()
	if got["err"] != provider.StateDeleting || got["fail"] != provider.StateDeleting || got["ok"] != provider.StateRunning {
		t.Fatalf("Update() = %v", got)
	}
	if !slices.Equal(fake.deleted, []string{"err"}) {
		t.Fatalf("deleted = %v, want [err]", fake.deleted)
	}

	now = now.Add(brokenDeleteRetry / 2)
	update()
	if len(fake.deleted) != 1 {
		t.Fatalf("deleted again before retry interval: %v", fake.deleted)
	}

	delete(fake.deleteErr, "fail")
	now = now.Add(brokenDeleteRetry)
	update()
	if !slices.Equal(fake.deleted, []string{"err", "err", "fail"}) {
		t.Fatalf("deleted = %v, want [err err fail]", fake.deleted)
	}

	// сервер ушёл — учёт по нему забыт
	fake.instances = fake.instances[2:]
	update()
	if len(g.brokenDeletes) != 0 {
		t.Fatalf("brokenDeletes = %v, want empty", g.brokenDeletes)
	}
}

// Сирот ищем не на каждый Update, а раз в orphanCheckInterval, и только
// старше OrphanAge.
func TestUpdateCleansUpOrphans(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	fake := newFake()
	fake.orphans = 2

	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	update := func() {
		t.Helper()
		if err := g.Update(context.Background(), func(string, provider.State) {}); err != nil {
			t.Fatalf("Update() = %v", err)
		}
	}

	update()
	update()
	now = now.Add(orphanCheckInterval)
	update()

	if len(fake.orphanChecks) != 2 {
		t.Fatalf("orphan checks = %d, want 2", len(fake.orphanChecks))
	}
	if want := now.Add(-selectelapi.OrphanAge); !fake.orphanChecks[1].Equal(want) {
		t.Fatalf("orphan cutoff = %v, want %v", fake.orphanChecks[1], want)
	}
}

// Сбой уборки только логируется: на ошибку Update раннер не создаёт серверы.
func TestUpdateOrphanCleanupError(t *testing.T) {
	fake := newFake()
	fake.orphansErr = errors.New("neutron unavailable")
	fake.instances = []selectelapi.Instance{
		{ID: "a", Status: selectelapi.StatusActive, Metadata: map[string]string{metadataGroup: "runner"}},
	}

	g := validGroup()
	logs := initGroupWithLogs(t, g, fake)

	if got := updateGroup(t, g); got["a"] != provider.StateRunning {
		t.Fatalf("Update() reported %v", got)
	}
	if !strings.Contains(logs.String(), "neutron unavailable") {
		t.Fatalf("cleanup error is not logged: %s", logs)
	}
}

func TestIncreaseRequest(t *testing.T) {
	fake := newFake()
	fake.images = map[string]string{"Ubuntu 24.04 LTS 64-bit": "image-latest"}
	fake.external = "ext-net"

	g := validGroup()
	g.ImageID = ""
	g.ImageName = "Ubuntu 24.04 LTS 64-bit"
	g.SubnetID = "subnet-1"
	g.SecurityGroupIDs = []string{"sg-1"}
	g.FloatingIP = true
	g.Preemptible = true
	g.Tags = []string{"ci"}
	g.Metadata = map[string]string{"team": "platform"}
	g.UserData = "#cloud-config\n"
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}

	req := fake.created[0]

	if !strings.HasPrefix(req.Name, "runner-") || len(req.Name) != len("runner-")+8 {
		t.Fatalf("server name = %q", req.Name)
	}
	if req.ImageID != "image-latest" {
		t.Fatalf("ImageID = %q, want the one resolved by name", req.ImageID)
	}
	if req.FlavorID != "flavor-sl1" || req.AvailabilityZone != "ru-9a" || req.DiskSizeGB != 30 {
		t.Fatalf("flavor/zone/disk = %q/%q/%d", req.FlavorID, req.AvailabilityZone, req.DiskSizeGB)
	}
	if req.VolumeType != "universal.ru-9a" {
		t.Fatalf("VolumeType = %q", req.VolumeType)
	}
	if req.NetworkID != "net-1" || req.SubnetID != "subnet-1" || !slices.Equal(req.SecurityGroupIDs, []string{"sg-1"}) {
		t.Fatalf("network = %q/%q/%v", req.NetworkID, req.SubnetID, req.SecurityGroupIDs)
	}
	if req.FloatingNetworkID != "ext-net" {
		t.Fatalf("FloatingNetworkID = %q, want the discovered external network", req.FloatingNetworkID)
	}
	if !slices.Equal(req.Tags, []string{"ci", tagPreemptible}) {
		t.Fatalf("tags = %v", req.Tags)
	}
	if req.Group != "runner" || req.UserData != "#cloud-config\n" {
		t.Fatalf("group = %q, user data = %q", req.Group, req.UserData)
	}

	wantMetadata := map[string]string{"team": "platform", metadataGroup: "runner", metadataManagedBy: NAME}
	for k, v := range wantMetadata {
		if req.Metadata[k] != v {
			t.Fatalf("metadata %s = %q, want %q", k, req.Metadata[k], v)
		}
	}
	if _, ok := g.Metadata[metadataGroup]; ok {
		t.Fatal("instanceMetadata() modified the configured metadata")
	}
	if len(g.Tags) != 1 {
		t.Fatal("instanceTags() modified the configured tags")
	}

	if !strings.HasPrefix(req.KeyName, "fleeting-runner-") {
		t.Fatalf("KeyName = %q", req.KeyName)
	}
	if !strings.HasPrefix(fake.keypairs[req.KeyName], "ssh-ed25519 ") {
		t.Fatalf("keypair %s = %q", req.KeyName, fake.keypairs[req.KeyName])
	}
	if len(g.settings.Key) == 0 {
		t.Fatal("generated private key was not stored in connector settings")
	}
}

func TestIncreaseExplicitVolumeTypeAndFloatingNetwork(t *testing.T) {
	fake := newFake()
	g := validGroup()
	g.VolumeType = "fast.ru-9b"
	g.FloatingIP = true
	g.FloatingNetworkID = "ext-chosen"
	initGroup(t, g, fake, provider.Settings{})

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if req := fake.created[0]; req.VolumeType != "fast.ru-9b" || req.FloatingNetworkID != "ext-chosen" {
		t.Fatalf("VolumeType = %q, FloatingNetworkID = %q", req.VolumeType, req.FloatingNetworkID)
	}
}

func TestIncreaseWithoutFloatingIP(t *testing.T) {
	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if req := fake.created[0]; req.FloatingNetworkID != "" || len(req.Tags) != 0 {
		t.Fatalf("FloatingNetworkID = %q, tags = %v", req.FloatingNetworkID, req.Tags)
	}
}

func TestInitNoExternalNetwork(t *testing.T) {
	g := validGroup()
	g.FloatingIP = true
	stubCloud(t, newFake())

	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err == nil || !strings.Contains(err.Error(), "no external network") {
		t.Fatalf("Init() = %v, want no external network", err)
	}
}

func TestCustomFlavor(t *testing.T) {
	fake := newFake()
	g := validGroup()
	g.Flavor = ""
	g.Cores = 4
	g.MemoryGB = 0.5
	g.AvailabilityZone = ""
	g.Placements = []Placement{{AvailabilityZone: "ru-9a"}, {AvailabilityZone: "ru-9b"}}
	initGroup(t, g, fake, provider.Settings{})

	if !slices.Equal(fake.customFlavors, []string{"custom-4-512"}) {
		t.Fatalf("custom flavors = %v, want one shared by all placements", fake.customFlavors)
	}

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if req := fake.created[0]; req.FlavorID != "custom-4-512" {
		t.Fatalf("FlavorID = %q", req.FlavorID)
	}
}

func TestInitUnknownFlavor(t *testing.T) {
	g := validGroup()
	g.Flavor = "SL1.no-such"
	stubCloud(t, newFake())

	_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
	if err == nil || !strings.Contains(err.Error(), "SL1.no-such not found") {
		t.Fatalf("Init() = %v, want SL1.no-such not found", err)
	}
}

func TestIncreaseWinRMHasNoSSHKey(t *testing.T) {
	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Protocol:             provider.ProtocolWinRM,
		Password:             "secret",
		UseStaticCredentials: true,
	}})

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if fake.created[0].KeyName != "" || len(fake.keypairs) != 0 {
		t.Fatal("keypair set for a winrm group")
	}
	if g.settings.Username != "Administrator" {
		t.Fatalf("Username = %q", g.settings.Username)
	}
}

func placementsGroup() *InstanceGroup {
	g := validGroup()
	g.AvailabilityZone, g.Flavor = "", ""
	g.Placements = []Placement{
		{AvailabilityZone: "ru-9a", Flavor: "SL1.2-4096"},
		{AvailabilityZone: "ru-9b", Flavor: "SL1.4-8192"},
	}
	return g
}

func TestIncreasePlacementFallback(t *testing.T) {
	fake := newFake()
	fake.create = func(req selectelapi.CreateInstanceRequest) error {
		if req.AvailabilityZone == "ru-9a" {
			return errors.New("quota exceeded")
		}
		return nil
	}

	g := placementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if len(fake.created) != 2 {
		t.Fatalf("create attempts = %d, want 2", len(fake.created))
	}

	second := fake.created[1]
	if second.AvailabilityZone != "ru-9b" || second.FlavorID != "flavor-sl1-big" || second.VolumeType != "universal.ru-9b" {
		t.Fatalf("second attempt = %+v", second)
	}
	if fake.created[0].Name == second.Name {
		t.Fatal("server name reused across attempts")
	}
}

// Ошибка, которая есть во всех размещениях (права, образ), перепробуется везде
// и вернётся раннеру со всеми зонами.
func TestIncreaseErrorInAllPlacements(t *testing.T) {
	fake := newFake()
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		return errors.New("forbidden")
	}

	g := placementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if err == nil || succeeded != 0 {
		t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
	}
	if len(fake.created) != 2 {
		t.Fatalf("create attempts = %d, want 2", len(fake.created))
	}
	for _, zone := range []string{"ru-9a", "ru-9b"} {
		if !strings.Contains(err.Error(), zone) {
			t.Fatalf("error %q does not mention %s", err, zone)
		}
	}
}

// Авария зоны приходит как 5xx: в другой зоне запрос пройдёт.
func TestIncreaseFallbackOnUnavailableZone(t *testing.T) {
	fake := newFake()
	fake.create = func(req selectelapi.CreateInstanceRequest) error {
		if req.AvailabilityZone == "ru-9a" {
			return errors.New("503 Service Unavailable")
		}
		return nil
	}
	g := placementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if len(fake.created) != 2 || fake.created[1].AvailabilityZone != "ru-9b" {
		t.Fatalf("create attempts = %+v, want a fallback to ru-9b", fake.created)
	}
}

func TestIncreasePartialSuccess(t *testing.T) {
	var calls int
	fake := newFake()
	// create вызывается под мьютексом фейка
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		calls++
		if calls%2 == 0 {
			return errors.New("out of quota")
		}
		return nil
	}

	g := validGroup()
	logs := initGroupWithLogs(t, g, fake)

	succeeded, err := g.Increase(context.Background(), 8)
	if succeeded != 4 {
		t.Fatalf("Increase() succeeded = %d, want 4", succeeded)
	}
	// ошибка при частичном успехе лишила бы раннер и числа созданных
	if err != nil {
		t.Fatalf("Increase() error = %v, want nil", err)
	}
	if !strings.Contains(logs.String(), "out of quota") {
		t.Fatalf("partial failure is not logged: %s", logs)
	}
}

func TestIncreaseImageNotFound(t *testing.T) {
	fake := newFake()
	g := validGroup()
	g.ImageID = ""
	g.ImageName = "No Such Image"
	initGroup(t, g, fake, provider.Settings{})

	succeeded, err := g.Increase(context.Background(), 1)
	if succeeded != 0 || err == nil || !strings.Contains(err.Error(), "No Such Image") {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if len(fake.created) != 0 {
		t.Fatal("server creation attempted without an image")
	}
}

func TestDecrease(t *testing.T) {
	fake := newFake()
	fake.deleteErr = map[string]error{"broken": errors.New("internal error")}
	g := validGroup()
	logs := initGroupWithLogs(t, g, fake)

	// порядок ответа — как в запросе, хотя удаление параллельное
	deleted, err := g.Decrease(context.Background(), []string{"a", "broken", "b", "c"})
	if err != nil || !slices.Equal(deleted, []string{"a", "b", "c"}) {
		t.Fatalf("Decrease() = %v, %v, want [a b c]", deleted, err)
	}
	if !strings.Contains(logs.String(), "could not delete instance broken: internal error") {
		t.Fatalf("partial failure is not logged: %s", logs)
	}

	deleted, err = g.Decrease(context.Background(), []string{"broken"})
	if len(deleted) != 0 || err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("Decrease() = %v, %v, want an error", deleted, err)
	}
}

// Удаления идут параллельно, но не больше cloudConcurrency разом.
func TestDecreaseIsParallel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFake()
		fake.deleteTakes = time.Second
		g := validGroup()
		initGroup(t, g, fake, provider.Settings{})

		ids := make([]string, 10)
		for i := range ids {
			ids[i] = fmt.Sprintf("id-%d", i)
		}

		start := time.Now()
		if deleted, err := g.Decrease(context.Background(), ids); err != nil || !slices.Equal(deleted, ids) {
			t.Fatalf("Decrease() = %v, %v", deleted, err)
		}
		if took := time.Since(start); took != 2*time.Second {
			t.Fatalf("Decrease() took %s, want two rounds of 5 deletions", took)
		}
	})
}

func TestConnectInfo(t *testing.T) {
	fake := newFake()
	fake.instances = []selectelapi.Instance{
		{ID: "a", InternalIP: "10.0.0.5", ExternalIP: "203.0.113.7"},
	}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	info, err := g.ConnectInfo(context.Background(), "a")
	if err != nil {
		t.Fatalf("ConnectInfo() = %v", err)
	}
	if info.ID != "a" || info.InternalAddr != "10.0.0.5" || info.ExternalAddr != "203.0.113.7" {
		t.Fatalf("ConnectInfo() = %+v", info)
	}
	if info.Username != "root" || len(info.Key) == 0 {
		t.Fatalf("ConnectInfo() credentials: username=%q has_key=%v", info.Username, len(info.Key) > 0)
	}

	if _, err := g.ConnectInfo(context.Background(), "missing"); err == nil {
		t.Fatalf("ConnectInfo(missing) = %v", err)
	}
}

func TestStaticSSHKey(t *testing.T) {
	pub, priv, err := generateSSHKeyPair()
	if err != nil {
		t.Fatal(err)
	}

	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Username:             "ci",
		Key:                  priv,
		UseStaticCredentials: true,
	}})

	if want := strings.TrimSpace(string(pub)); fake.keypairs[g.keyName] != want {
		t.Fatalf("keypair = %q, want %q", fake.keypairs[g.keyName], want)
	}
}

// Каждый запуск — своя keypair, Shutdown удаляет только её.
func TestShutdownDeletesKeypair(t *testing.T) {
	fake := newFake()
	fake.keypairs = map[string]string{"fleeting-runner-previous": "ssh-ed25519 AAAA"}

	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})
	if len(fake.keypairs) != 2 {
		t.Fatalf("keypairs after Init = %v", fake.keypairs)
	}

	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if _, ok := fake.keypairs["fleeting-runner-previous"]; !ok || len(fake.keypairs) != 1 {
		t.Fatalf("keypairs after Shutdown = %v", fake.keypairs)
	}
}

func TestInitErrors(t *testing.T) {
	orig := newCloud
	t.Cleanup(func() { newCloud = orig })
	clearEnv(t)

	var built bool
	newCloud = func(context.Context, selectelapi.Auth) (selectelapi.Cloud, error) {
		built = true
		return newFake(), nil
	}

	t.Run("invalid config", func(t *testing.T) {
		g := validGroup()
		g.ProjectID = ""
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err == nil {
			t.Fatal("Init() = nil for an invalid config")
		}
		if built {
			t.Fatal("api client built although the config is invalid")
		}
	})

	t.Run("unreadable password file", func(t *testing.T) {
		g := validGroup()
		g.password = ""
		g.PasswordFile = "/nonexistent/password"
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err == nil {
			t.Fatal("Init() = nil for a missing password_file")
		}
	})

	t.Run("unreadable user data file", func(t *testing.T) {
		g := validGroup()
		g.UserDataFile = "/nonexistent/user-data.yml"
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{}); err == nil {
			t.Fatal("Init() = nil for a missing user_data_file")
		}
	})

	t.Run("invalid static ssh key", func(t *testing.T) {
		g := validGroup()
		settings := provider.Settings{ConnectorConfig: provider.ConnectorConfig{
			Key:                  []byte("not a key"),
			UseStaticCredentials: true,
		}}
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), settings); err == nil {
			t.Fatal("Init() = nil for an invalid static ssh key")
		}
	})

	t.Run("client cannot be built", func(t *testing.T) {
		newCloud = func(context.Context, selectelapi.Auth) (selectelapi.Cloud, error) {
			return nil, errors.New("could not authenticate in selectel keystone: 401")
		}

		g := validGroup()
		_, err := g.Init(context.Background(), hclog.NewNullLogger(), provider.Settings{})
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("Init() = %v, want the auth error", err)
		}
	})
}

// Статический пароль по SSH: ключа нет, keypair не нужна.
func TestStaticSSHPasswordHasNoKey(t *testing.T) {
	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Password:             "secret",
		UseStaticCredentials: true,
	}})

	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	if fake.created[0].KeyName != "" || len(fake.keypairs) != 0 {
		t.Fatal("keypair set without a key")
	}
	if len(g.settings.Key) != 0 {
		t.Fatal("a key was generated despite use_static_credentials")
	}
}

func TestUpdateListError(t *testing.T) {
	fake := newFake()
	fake.listErr = errors.New("unavailable")
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	called := false
	err := g.Update(context.Background(), func(string, provider.State) { called = true })
	if err == nil || called {
		t.Fatalf("Update() = %v, callback called = %v", err, called)
	}
}

func TestDecreaseEmpty(t *testing.T) {
	g := validGroup()
	initGroup(t, g, newFake(), provider.Settings{})

	deleted, err := g.Decrease(context.Background(), nil)
	if err != nil || len(deleted) != 0 {
		t.Fatalf("Decrease(nil) = %v, %v", deleted, err)
	}
}

func TestHeartbeatAndSuspendResume(t *testing.T) {
	g := validGroup()
	initGroup(t, g, newFake(), provider.Settings{})

	if err := g.Heartbeat(context.Background(), "a"); err != nil {
		t.Fatalf("Heartbeat() = %v", err)
	}
	if _, err := g.Suspend(context.Background(), []string{"a"}); !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
		t.Fatalf("Suspend() = %v", err)
	}
	if _, err := g.Resume(context.Background(), []string{"a"}); !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
		t.Fatalf("Resume() = %v", err)
	}
}

// Shutdown зовут и после неудачного Init, когда клиента ещё нет.
func TestShutdownWithoutInit(t *testing.T) {
	if err := validGroup().Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

func TestRandomSuffix(t *testing.T) {
	a, b := randomSuffix(), randomSuffix()
	if len(a) != 8 || a == b {
		t.Fatalf("randomSuffix() = %q, %q", a, b)
	}
}

// Цикл раннера однопоточный: пока Increase не вернулся, не идут ни Update, ни
// удаление. Поэтому он возвращается, не дожидаясь ACTIVE, а исход разбирает
// Update.
func TestIncreaseDoesNotWaitForServers(t *testing.T) {
	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 3 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}

	// принятые серверы уже видны раннеру как creating
	for id, state := range updateGroup(t, g) {
		if state != provider.StateCreating {
			t.Fatalf("state[%s] = %s, want creating", id, state)
		}
	}
	if len(g.pending) != 3 {
		t.Fatalf("pending = %v, want 3 servers still in BUILD", g.pending)
	}

	fake.finish(t, g)
	if len(g.pending) != 0 || g.failures != 0 {
		t.Fatalf("pending = %v, failures = %d after all servers came up", g.pending, g.failures)
	}
}

// Сервер, принятый и упавший в ERROR: причина видна в логе и в ответе раннеру,
// отказ учтён один раз, сколько бы Update его ни видел.
func TestUpdateSettlesFailedServerOnce(t *testing.T) {
	fake := newFake()
	fake.fault = func(selectelapi.CreateInstanceRequest) string { return "No valid host was found" }

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	logs := initGroupWithLogs(t, g, fake)

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	fake.finish(t, g)

	_, err := g.Increase(context.Background(), 1)
	for _, want := range []string{"ru-9a", "SL1.2-4096", "No valid host was found"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Increase() during backoff = %v, want it to mention %q", err, want)
		}
	}
	if !strings.Contains(logs.String(), `status=ERROR fault="No valid host was found"`) {
		t.Fatalf("fault of the deleted server is not logged: %s", logs)
	}

	// пауза прошла, Nova сервер ещё не убрала — это не новый отказ
	now = now.Add(backoffMin)
	updateGroup(t, g)
	if g.failures != 1 {
		t.Fatalf("failures = %d, want 1", g.failures)
	}
}

// Поднявшийся сервер, сломавшийся потом (вытеснен, выключен), — не отказ
// создания: ни паузы, ни штрафа размещению.
func TestLaterBreakageIsNotCreationFailure(t *testing.T) {
	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	fake.finish(t, g)
	fake.instances[0].Status = selectelapi.StatusExpired
	updateGroup(t, g)

	if g.failures != 0 || len(g.exhaustedUntil) != 0 {
		t.Fatalf("failures = %d, exhausted = %v, want none", g.failures, g.exhaustedUntil)
	}
}

// Сервер исчез из проекта, не поднявшись, — учёт по нему забыт.
func TestPendingForgottenWhenServerDisappears(t *testing.T) {
	fake := newFake()
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	fake.instances = nil
	updateGroup(t, g)

	if len(g.pending) != 0 || g.failures != 0 {
		t.Fatalf("pending = %v, failures = %d, want none", g.pending, g.failures)
	}
}

// Нехватка ресурсов зоны приходит уже после того, как запрос принят (сервер
// уходит в ERROR с «No valid host»). Increase к этому моменту вернулся,
// поэтому fallback срабатывает на следующем запросе: размещение уходит в
// конец очереди, а через placementCooldown возвращается.
func TestAsyncExhaustionMovesPlacementToTheEnd(t *testing.T) {
	exhausted := true
	fake := newFake()
	fake.fault = func(req selectelapi.CreateInstanceRequest) string {
		if exhausted && req.AvailabilityZone == "ru-9a" {
			return "No valid host was found"
		}
		return ""
	}

	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	g := placementsGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	increase := func() string {
		t.Helper()
		succeeded, err := g.Increase(context.Background(), 1)
		if err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		fake.finish(t, g)
		skipBackoff(g)
		return fake.created[len(fake.created)-1].AvailabilityZone
	}

	if zone := increase(); zone != "ru-9a" {
		t.Fatalf("first request went to %s, want the first placement", zone)
	}
	if zone := increase(); zone != "ru-9b" {
		t.Fatalf("request after the async failure went to %s, want the next placement", zone)
	}

	exhausted = false
	now = now.Add(placementCooldown - time.Second)
	if zone := increase(); zone != "ru-9b" {
		t.Fatalf("request within the cooldown went to %s", zone)
	}

	now = now.Add(2 * time.Second)
	if zone := increase(); zone != "ru-9a" {
		t.Fatalf("request after the cooldown went to %s, want the first placement again", zone)
	}
}

// Любой отказ сервера отправляет размещение в конец очереди.
func TestAsyncAnyErrorMovesPlacementToTheEnd(t *testing.T) {
	fake := newFake()
	fake.fault = func(selectelapi.CreateInstanceRequest) string {
		return "image is broken"
	}
	g := placementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	for range 2 {
		if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		fake.finish(t, g)
		skipBackoff(g)
	}

	if fake.created[0].AvailabilityZone != "ru-9a" || fake.created[1].AvailabilityZone != "ru-9b" {
		t.Fatalf("zones = %s, %s, want the failed placement moved to the end", fake.created[0].AvailabilityZone, fake.created[1].AvailabilityZone)
	}
}

func threeZoneGroup(strategy string) *InstanceGroup {
	g := validGroup()
	g.AvailabilityZone, g.Flavor = "", ""
	g.Placements = []Placement{
		{AvailabilityZone: "ru-9a", Flavor: "SL1.2-4096"},
		{AvailabilityZone: "ru-9b", Flavor: "SL1.2-4096"},
		{AvailabilityZone: "ru-9c", Flavor: "SL1.2-4096"},
	}
	g.PlacementStrategy = strategy
	return g
}

// round_robin раскладывает серверы по зонам по очереди.
func TestRoundRobinSpreadsAcrossZones(t *testing.T) {
	fake := newFake()
	g := threeZoneGroup(strategyRoundRobin)
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 6); err != nil || succeeded != 6 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}

	perZone := map[string]int{}
	for _, req := range fake.created {
		perZone[req.AvailabilityZone]++
	}
	for _, zone := range []string{"ru-9a", "ru-9b", "ru-9c"} {
		if perZone[zone] != 2 {
			t.Fatalf("servers per zone = %v, want 2 in each", perZone)
		}
	}
}

// Отказавшая зона уходит в конец, round_robin крутится по живым, а запрос,
// попавший на мёртвую зону, сразу уходит в следующую.
func TestRoundRobinSkipsFailedZone(t *testing.T) {
	fake := newFake()
	fake.create = func(req selectelapi.CreateInstanceRequest) error {
		if req.AvailabilityZone == "ru-9b" {
			return errors.New("503 Service Unavailable")
		}
		return nil
	}
	g := threeZoneGroup(strategyRoundRobin)
	initGroup(t, g, fake, provider.Settings{})

	var zones []string
	for range 4 {
		if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		zones = append(zones, fake.created[len(fake.created)-1].AvailabilityZone)
	}

	want := []string{"ru-9a", "ru-9c", "ru-9c", "ru-9a"}
	if strings.Join(zones, ",") != strings.Join(want, ",") {
		t.Fatalf("zones = %v, want %v", zones, want)
	}
}

// random начинает с любой зоны, фолбэк всё равно обходит все.
func TestRandomCoversAllZones(t *testing.T) {
	fake := newFake()
	g := threeZoneGroup(strategyRandom)
	initGroup(t, g, fake, provider.Settings{})

	seen := map[string]bool{}
	for range 200 {
		order := g.orderedPlacements()
		if len(order) != 3 {
			t.Fatalf("placements = %v, want all 3", order)
		}
		seen[order[0].AvailabilityZone] = true
	}
	if len(seen) != 3 {
		t.Fatalf("first placements seen = %v, want all 3 zones", seen)
	}
}

// Образ по имени ищется в зоне каждого размещения; где его нет — следующая зона.
func TestImageNameResolvedPerZone(t *testing.T) {
	fake := newFake()
	fake.images = map[string]string{"gitlab-fleeting-worker": "image-1"}
	fake.imageMissingIn = map[string]bool{"ru-9a": true}

	g := placementsGroup()
	g.ImageID, g.ImageName = "", "gitlab-fleeting-worker"
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	if len(fake.created) != 1 || fake.created[0].AvailabilityZone != "ru-9b" || fake.created[0].ImageID != "image-1" {
		t.Fatalf("created = %+v, want one server in ru-9b", fake.created)
	}
}

// Размещения в конце очереди не выключены: если ресурсы кончились везде,
// пробуем все в порядке из конфига, а не отказываем раннеру без попытки.
func TestAllPlacementsExhaustedAreStillTried(t *testing.T) {
	fake := newFake()
	fake.fault = func(selectelapi.CreateInstanceRequest) string {
		return "No valid host was found"
	}
	g := placementsGroup()
	initGroup(t, g, fake, provider.Settings{})

	var zones []string
	for range 3 {
		if succeeded, err := g.Increase(context.Background(), 1); err != nil || succeeded != 1 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		fake.finish(t, g)
		skipBackoff(g)
		zones = append(zones, fake.created[len(fake.created)-1].AvailabilityZone)
	}

	want := []string{"ru-9a", "ru-9b", "ru-9a"}
	if strings.Join(zones, ",") != strings.Join(want, ",") {
		t.Fatalf("zones tried = %v, want %v", zones, want)
	}
}

// skipBackoff — для тестов порядка размещений, где пауза после отказа мешает.
func skipBackoff(g *InstanceGroup) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures = 0
	g.retryAt = time.Time{}
	g.probeUntil = time.Time{}
}

// Отказали все размещения — до конца паузы в облако не ходим, после неё
// шлём один пробный сервер, а не всю пачку.
func TestBackoffAfterAllPlacementsFail(t *testing.T) {
	fake := newFake()
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		return errors.New("quota exceeded")
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := placementsGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 5); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
	}
	attempts := len(fake.created)

	now = now.Add(backoffMin - time.Second)
	succeeded, err := g.Increase(context.Background(), 5)
	if succeeded != 0 || err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("Increase() during backoff = %d, %v, want the last error", succeeded, err)
	}
	if len(fake.created) != attempts {
		t.Fatalf("create attempts during backoff = %d, want none", len(fake.created)-attempts)
	}

	now = now.Add(2 * time.Second)
	if succeeded, err := g.Increase(context.Background(), 5); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
	}
	// один сервер по всем размещениям
	if got := len(fake.created) - attempts; got != len(g.placements) {
		t.Fatalf("create attempts after backoff = %d, want %d", got, len(g.placements))
	}
}

// Пауза удваивается с каждым отказом и упирается в backoffMax.
func TestBackoffGrowsAndIsCapped(t *testing.T) {
	fake := newFake()
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		return errors.New("forbidden")
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	var delays []time.Duration
	for range 8 {
		if succeeded, err := g.Increase(context.Background(), 1); succeeded != 0 || err == nil {
			t.Fatalf("Increase() = %d, %v, want an error", succeeded, err)
		}
		delays = append(delays, g.retryAt.Sub(now))
		now = g.retryAt
	}

	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, backoffMax, backoffMax, backoffMax}
	if !slices.Equal(delays, want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
}

// Пачка серверов, разом упавших в ERROR, — один отказ, а не N.
func TestBackoffCountsAsyncBatchOnce(t *testing.T) {
	fake := newFake()
	fake.fault = func(selectelapi.CreateInstanceRequest) string {
		return "No valid host was found"
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, err := g.Increase(context.Background(), 5); err != nil || succeeded != 5 {
		t.Fatalf("Increase() = %d, %v", succeeded, err)
	}
	fake.finish(t, g)

	if g.failures != 1 || !g.retryAt.Equal(now.Add(backoffMin)) {
		t.Fatalf("failures = %d, retry in %s, want 1 and %s", g.failures, g.retryAt.Sub(now), backoffMin)
	}
	if succeeded, err := g.Increase(context.Background(), 1); succeeded != 0 || err == nil {
		t.Fatalf("Increase() = %d, %v, want backoff", succeeded, err)
	}
}

// Удаление упавших длится дольше паузы — пачка всё равно один отказ.
func TestBackoffCountsBatchOnceWithSlowDeletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFake()
		fake.deleteTakes = 2 * backoffMin
		fake.fault = func(selectelapi.CreateInstanceRequest) string { return "No valid host was found" }
		g := validGroup()
		initGroup(t, g, fake, provider.Settings{})

		if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 3 {
			t.Fatalf("Increase() = %d, %v", succeeded, err)
		}
		fake.finish(t, g)

		if g.failures != 1 {
			t.Fatalf("failures = %d, want 1", g.failures)
		}
	})
}

// Пока пробный сервер создаётся, новых не просим; поднялся — снова полная
// скорость.
func TestBackoffProbeAndReset(t *testing.T) {
	fail := true
	fake := newFake()
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		if fail {
			return errors.New("quota exceeded")
		}
		return nil
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, _ := g.Increase(context.Background(), 3); succeeded != 0 {
		t.Fatalf("Increase() = %d, want 0", succeeded)
	}

	fail = false
	now = now.Add(backoffMin)
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 1 {
		t.Fatalf("probe Increase() = %d, %v, want 1", succeeded, err)
	}
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 0 {
		t.Fatalf("Increase() while probing = %d, %v, want 0 and no error", succeeded, err)
	}

	fake.finish(t, g)

	before := len(fake.created)
	if succeeded, err := g.Increase(context.Background(), 3); err != nil || succeeded != 3 {
		t.Fatalf("Increase() after the probe came up = %d, %v, want 3", succeeded, err)
	}
	if got := len(fake.created) - before; got != 3 {
		t.Fatalf("create attempts = %d, want 3", got)
	}
}

// Застрявший пробный сервер не держит группу вечно: через backoffMax — новый.
func TestBackoffProbeTimeout(t *testing.T) {
	fail := true
	fake := newFake()
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		if fail {
			return errors.New("forbidden")
		}
		return nil
	}

	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	g := validGroup()
	g.now = func() time.Time { return now }
	initGroup(t, g, fake, provider.Settings{})

	_, _ = g.Increase(context.Background(), 1)
	fail = false
	now = now.Add(backoffMin)
	if succeeded, _ := g.Increase(context.Background(), 1); succeeded != 1 {
		t.Fatalf("probe Increase() = %d, want 1", succeeded)
	}

	now = now.Add(backoffMax - time.Second)
	if succeeded, _ := g.Increase(context.Background(), 1); succeeded != 0 {
		t.Fatalf("Increase() while probing = %d, want 0", succeeded)
	}
	now = now.Add(time.Second)
	if succeeded, _ := g.Increase(context.Background(), 1); succeeded != 1 {
		t.Fatalf("Increase() after the probe timeout = %d, want a new probe", succeeded)
	}
}

// Частичный успех и отменённый запрос раннера паузу не включают.
func TestBackoffNotOnPartialSuccessOrCancel(t *testing.T) {
	var calls int
	fake := newFake()
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		calls++
		if calls%2 == 0 {
			return errors.New("quota")
		}
		return nil
	}
	g := validGroup()
	initGroup(t, g, fake, provider.Settings{})

	if succeeded, _ := g.Increase(context.Background(), 4); succeeded != 2 {
		t.Fatalf("Increase() = %d, want 2", succeeded)
	}
	fake.finish(t, g)
	if g.failures != 0 {
		t.Fatalf("failures after partial success = %d, want 0", g.failures)
	}

	ctx, cancel := context.WithCancel(context.Background())
	fake.create = func(selectelapi.CreateInstanceRequest) error {
		cancel()
		return context.Canceled
	}
	if succeeded, _ := g.Increase(ctx, 1); succeeded != 0 {
		t.Fatalf("Increase() = %d, want 0", succeeded)
	}
	if g.failures != 0 {
		t.Fatalf("failures after a cancelled request = %d, want 0", g.failures)
	}
}
