package selectel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	mrand "math/rand/v2"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"golang.org/x/sync/errgroup"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/AlexeySetevoi/selectel-fleeting-plugin/internal/selectelapi"
)

const (
	// сколько серверов создаём или удаляем одновременно
	cloudConcurrency = 5

	// на сколько размещение уходит в конец очереди после отказа
	placementCooldown = 10 * time.Minute

	// как часто Update ищет брошенные порты и адреса
	orphanCheckInterval = 5 * time.Minute

	// как часто Update повторяет удаление сломанного сервера
	brokenDeleteRetry = time.Minute

	// пауза после отказа всех размещений, удваивается до backoffMax;
	// backoffMax же — сколько ждём исхода пробного сервера
	backoffMin = 10 * time.Second
	backoffMax = 5 * time.Minute
)

// подменяется в тестах
var newCloud = selectelapi.NewOpenStack

// Порядок, в котором пробуются размещения для нового сервера.
const (
	// ordered — всегда с первого из конфига, остальные только как фолбэк
	strategyOrdered = "ordered"
	// round_robin — каждый новый сервер начинает со следующего размещения
	strategyRoundRobin = "round_robin"
	// random — со случайного
	strategyRandom = "random"
)

// Placement — один вариант размещения сервера, см. InstanceGroup.Placements.
type Placement struct {
	AvailabilityZone string `json:"availability_zone"`
	Flavor           string `json:"flavor"`
}

type InstanceGroup struct {
	// Name — префикс имён серверов и значение metadata fleeting-group, по
	// которому плагин узнаёт свои машины в проекте.
	Name string `json:"name"`

	// Сервисный пользователь; всё можно задать и переменными OS_* из
	// RC-файла Selectel, они важнее конфига.
	AuthURL      string `json:"auth_url"`
	AccountID    string `json:"account_id"`
	ProjectID    string `json:"project_id"`
	Username     string `json:"username"`
	PasswordFile string `json:"password_file"`
	Region       string `json:"region"`

	AvailabilityZone string `json:"availability_zone"`
	Flavor           string `json:"flavor"`

	// Placements — упорядоченный список вариантов размещения: при любой
	// ошибке создания пробуем следующий. Взаимоисключающе с
	// AvailabilityZone/Flavor.
	Placements []Placement `json:"placements"`

	// PlacementStrategy — с какого размещения начинать: ordered (по
	// умолчанию), round_robin или random. Фолбэк при отказе идёт по всем
	// остальным размещениям по кругу.
	PlacementStrategy string `json:"placement_strategy"`

	// Cores и MemoryGB — произвольная конфигурация вместо Flavor: плагин
	// заводит под неё приватный флейвор.
	Cores    int     `json:"cores"`
	MemoryGB float64 `json:"memory_gb"`

	// ImageID и ImageName взаимоисключающие. По имени берётся самый свежий
	// образ при каждом создании, так что новые сборки подхватываются без
	// правки конфига.
	ImageID   string `json:"image_id"`
	ImageName string `json:"image_name"`

	VolumeType string `json:"volume_type"`
	DiskSizeGB int    `json:"disk_size_gb"`

	NetworkID        string   `json:"network_id"`
	SubnetID         string   `json:"subnet_id"`
	SecurityGroupIDs []string `json:"security_group_ids"`

	// FloatingIP выдаёт серверу публичный адрес. Адрес создаётся вместе с
	// сервером и удаляется вместе с ним.
	FloatingIP        bool   `json:"floating_ip"`
	FloatingNetworkID string `json:"floating_network_id"`

	Preemptible bool `json:"preemptible"`

	Tags     []string          `json:"tags"`
	Metadata map[string]string `json:"metadata"`

	// UserData и UserDataFile взаимоисключающие: cloud-init для Linux,
	// cloudbase-init для Windows.
	UserData     string `json:"user_data"`
	UserDataFile string `json:"user_data_file"`

	log      hclog.Logger
	settings provider.Settings
	client   selectelapi.Cloud
	password string

	placements []Placement
	// ID флейвора по имени из конфига; "" — произвольная конфигурация
	flavorIDs map[string]string

	publicKey string
	keyName   string

	now             func() time.Time
	mu              sync.Mutex
	exhaustedUntil  map[Placement]time.Time
	nextOrphanCheck time.Time
	// следующее стартовое размещение для round_robin
	nextPlacement int

	// pending — принятые запросы, исход которых ещё не известен, ключ — id
	// сервера. Increase ACTIVE не ждёт, иначе встаёт весь цикл раннера (он
	// однопоточный); исход разбирает Update (см. settlePending).
	pending map[string]Placement

	// brokenDeletes — когда Update последний раз удалял сломанный сервер,
	// warned — последний залогированный незнакомый статус; ключ — id сервера
	brokenDeletes map[string]time.Time
	warned        map[string]string

	// Бэкоф: fleeting повторяет Increase каждые 2 с без паузы, и без неё
	// каждая попытка — порт, сервер и том, которые тут же удаляются.
	// failures — отказы подряд, до retryAt в облако не ходим; пока не истёк
	// probeUntil, ждём исхода пробного сервера; lastErr — для ответа раннеру.
	failures   int
	retryAt    time.Time
	probeUntil time.Time
	lastErr    error
}

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	g.settings = settings
	g.applyEnv()
	g.log = log.With("project_id", g.ProjectID, "region", g.Region, "name", g.Name)

	if err := g.validate(); err != nil {
		return provider.ProviderInfo{}, err
	}
	if err := g.populate(); err != nil {
		return provider.ProviderInfo{}, err
	}
	g.warnInsecure()

	client, err := newCloud(ctx, selectelapi.Auth{
		AuthURL:   g.AuthURL,
		AccountID: g.AccountID,
		Username:  g.Username,
		Password:  g.password,
		ProjectID: g.ProjectID,
		Region:    g.Region,
	})
	if err != nil {
		return provider.ProviderInfo{}, err
	}
	g.client = client

	if err := g.resolveFlavors(ctx); err != nil {
		return provider.ProviderInfo{}, err
	}

	if g.FloatingIP && g.FloatingNetworkID == "" {
		if g.FloatingNetworkID, err = g.client.ExternalNetworkID(ctx); err != nil {
			return provider.ProviderInfo{}, err
		}
	}

	if err := g.setupSSHKey(); err != nil {
		return provider.ProviderInfo{}, err
	}
	if g.publicKey != "" {
		// своя keypair на каждый запуск: при перезапуске раннера старый процесс
		// удаляет свою, не задевая новую
		name := "fleeting-" + g.Name + "-" + randomSuffix()
		if err := g.client.CreateKeypair(ctx, name, g.publicKey); err != nil {
			return provider.ProviderInfo{}, err
		}
		g.keyName = name
	}

	g.pending = map[string]Placement{}
	g.exhaustedUntil = map[Placement]time.Time{}
	if g.now == nil {
		g.now = time.Now
	}

	return provider.ProviderInfo{
		ID:        path.Join("selectel", g.ProjectID, g.Region, g.Name),
		MaxSize:   math.MaxInt,
		Version:   Version.String(),
		BuildInfo: Version.BuildInfo(),
	}, nil
}

// resolveFlavors переводит имена флейворов в ID один раз при старте:
// опечатка в имени видна сразу, а не при первом создании.
func (g *InstanceGroup) resolveFlavors(ctx context.Context) error {
	g.flavorIDs = map[string]string{}

	for _, p := range g.placements {
		if _, ok := g.flavorIDs[p.Flavor]; ok {
			continue
		}

		var (
			id  string
			err error
		)
		if p.Flavor == "" {
			ramMB := int(g.MemoryGB * 1024)
			id, err = g.client.CustomFlavor(ctx, g.Cores, ramMB)
			if err != nil {
				return fmt.Errorf("could not get flavor for %d vcpu / %d MB: %w", g.Cores, ramMB, err)
			}
			g.log.Info("using custom flavor", "flavor_id", id, "cores", g.Cores, "ram_mb", ramMB)
		} else if id, err = g.client.FlavorID(ctx, p.Flavor); err != nil {
			return fmt.Errorf("could not resolve flavor: %w", err)
		}

		g.flavorIDs[p.Flavor] = id
	}

	return nil
}

// Update отдаёт все серверы группы.
//
// Инстанс в timeout или не возвращённый Update 5 циклов подряд taskscaler
// забывает без Decrease, и сервер остаётся в проекте навсегда. Поэтому
// сломанные серверы удаляем здесь сами, а незнакомый статус не пропускаем.
func (g *InstanceGroup) Update(ctx context.Context, update func(instance string, state provider.State)) error {
	instances, err := g.client.ListInstances(ctx, g.Name+"-")
	if err != nil {
		return fmt.Errorf("could not list instances: %w", err)
	}

	instances = slices.DeleteFunc(instances, func(instance selectelapi.Instance) bool {
		return instance.Metadata[metadataGroup] != g.Name
	})

	// до удаления сломанных: оно небыстрое, и отказы одной пачки разошлись бы
	// по времени дальше паузы, то есть посчитались бы несколько раз (см. fail)
	for _, instance := range instances {
		g.settlePending(instance)
	}

	seen := make(map[string]struct{}, len(instances))
	for _, instance := range instances {
		seen[instance.ID] = struct{}{}

		if broken(instance.Status) {
			g.deleteBroken(ctx, instance)
		}

		state, ok := mapStatus(instance.Status)
		if !ok {
			// держим в учёте, пока статус не прояснится
			g.warnUnrecognized(instance.ID, instance.Status)
			state = provider.StateCreating
		}
		g.log.Debug("instance status", "id", instance.ID, "status", instance.Status, "state", state)

		update(instance.ID, state)
	}
	g.forgetUnseen(seen)
	g.cleanupOrphans(ctx)

	return nil
}

// settlePending разбирает исход принятого запроса на создание: сервер либо
// поднялся, либо сломался («No valid host» приходит именно так). Сломанный
// удалит deleteBroken, раннер запросит замену — к тому моменту размещение уже
// в конце очереди, а Increase на паузе (см. fail).
func (g *InstanceGroup) settlePending(instance selectelapi.Instance) {
	active := instance.Status == selectelapi.StatusActive
	if !active && !broken(instance.Status) {
		return
	}

	g.mu.Lock()
	p, ok := g.pending[instance.ID]
	delete(g.pending, instance.ID)
	g.mu.Unlock()
	if !ok {
		return
	}

	if active {
		g.log.Info("instance created", "id", instance.ID, "instance_name", instance.Name)
		g.succeed()
		return
	}

	err := fmt.Errorf("zone %s flavor %s: server went to %s: %s", p.AvailabilityZone, p.Flavor, instance.Status, instance.Fault)
	g.log.Error("instance creation failed after the request was accepted", "id", instance.ID, "error", err)
	g.deferPlacement(p)
	g.fail(err)
}

// deleteBroken удаляет сервер, который сам не вернётся, не чаще раза в
// brokenDeleteRetry: пока Nova его не убрала, Update видит его снова. Ошибка
// только в лог — повторим на следующем цикле.
func (g *InstanceGroup) deleteBroken(ctx context.Context, instance selectelapi.Instance) {
	now := g.now()

	g.mu.Lock()
	if at, ok := g.brokenDeletes[instance.ID]; ok && now.Sub(at) < brokenDeleteRetry {
		g.mu.Unlock()
		return
	}
	if g.brokenDeletes == nil {
		g.brokenDeletes = map[string]time.Time{}
	}
	g.brokenDeletes[instance.ID] = now
	g.mu.Unlock()

	g.log.Warn("instance is broken, deleting", "id", instance.ID, "instance_name", instance.Name, "status", instance.Status, "fault", instance.Fault)

	if err := g.client.DeleteInstance(ctx, instance.ID, g.Name); err != nil {
		g.log.Error("could not delete broken instance", "id", instance.ID, "error", err)
	}
}

func (g *InstanceGroup) warnUnrecognized(id, status string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.warned[id] == status {
		return
	}
	if g.warned == nil {
		g.warned = map[string]string{}
	}
	g.warned[id] = status

	g.log.Warn("unrecognized instance status, reporting as creating", "id", id, "status", status)
}

// forgetUnseen чистит учёт по серверам, которых в проекте больше нет.
func (g *InstanceGroup) forgetUnseen(seen map[string]struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for id := range g.pending {
		if _, ok := seen[id]; !ok {
			delete(g.pending, id)
		}
	}
	for id := range g.brokenDeletes {
		if _, ok := seen[id]; !ok {
			delete(g.brokenDeletes, id)
		}
	}
	for id := range g.warned {
		if _, ok := seen[id]; !ok {
			delete(g.warned, id)
		}
	}
}

// cleanupOrphans убирает порты и адреса группы, оставшиеся без сервера:
// плагин упал между созданием порта и сервера или сервер удалили руками.
// Не чаще раза в orphanCheckInterval. Ошибка только в лог: на ошибку Update
// раннер отвечает отказом создавать серверы.
func (g *InstanceGroup) cleanupOrphans(ctx context.Context) {
	now := g.now()
	if now.Before(g.nextOrphanCheck) {
		return
	}
	g.nextOrphanCheck = now.Add(orphanCheckInterval)

	deleted, err := g.client.CleanupOrphans(ctx, g.Name, now.Add(-selectelapi.OrphanAge))
	if deleted > 0 {
		g.log.Info("deleted orphaned ports and floating ips", "count", deleted)
	}
	if err != nil {
		g.log.Error("could not clean up orphaned ports and floating ips", "error", err)
	}
}

// Increase возвращается, как только Nova приняла запросы: сервер с этого
// момента виден в Update как creating. Ошибки квоты, прав и конфигурации
// приходят сразу и попадают в ответ; то, что выясняется позже (нехватка
// ресурсов в зоне), ловит Update (см. settlePending). Если отказали все
// запросы, следующие ждут паузы (см. admit).
//
// Ошибку возвращаем, только если не создан ни один сервер: gRPC-слой fleeting
// при ошибке теряет число созданных, раннер счёл бы его нулём и заказал
// серверы повторно.
func (g *InstanceGroup) Increase(ctx context.Context, delta int) (int, error) {
	delta, err := g.admit(delta)
	if delta == 0 {
		return 0, err
	}

	var (
		mu        sync.Mutex
		errs      []error
		succeeded int
	)

	var eg errgroup.Group
	eg.SetLimit(cloudConcurrency)

	for range delta {
		eg.Go(func() error {
			id, placement, err := g.createInstance(ctx)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				errs = append(errs, err)
				return nil
			}

			g.log.Info("instance requested", "id", id, "availability_zone", placement.AvailabilityZone, "flavor", placement.Flavor)
			g.addPending(id, placement)
			succeeded++
			return nil
		})
	}
	_ = eg.Wait()

	err = errors.Join(errs...)
	if succeeded == 0 {
		// отменённый запрос раннера — не отказ облака
		if ctx.Err() == nil {
			g.fail(err)
		}
		return 0, err
	}
	if err != nil {
		g.log.Error("some instances were not created", "requested", delta, "succeeded", succeeded, "error", err)
	}
	return succeeded, nil
}

func (g *InstanceGroup) addPending(id string, p Placement) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pending[id] = p
}

// admit решает, сколько серверов можно запросить сейчас: во время паузы —
// ни одного, после неё — один пробный, пока какой-нибудь сервер не поднимется.
func (g *InstanceGroup) admit(delta int) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.failures == 0 {
		return delta, nil
	}

	now := g.now()
	if now.Before(g.retryAt) {
		return 0, fmt.Errorf("backing off after %d failed attempts, next attempt in %s: %w",
			g.failures, g.retryAt.Sub(now).Round(time.Second), g.lastErr)
	}
	if now.Before(g.probeUntil) {
		return 0, nil
	}

	g.probeUntil = now.Add(backoffMax)
	g.log.Info("requesting a probe instance after failures", "failures", g.failures)
	return 1, nil
}

// fail считает отказ и откладывает следующую попытку. Отказы внутри уже идущей
// паузы не считаются: пачка серверов, упавших разом, — один отказ.
func (g *InstanceGroup) fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	if now.Before(g.retryAt) {
		return
	}

	g.failures++
	delay := backoffMax
	if shift := g.failures - 1; shift < 16 {
		delay = min(backoffMin<<shift, backoffMax)
	}
	g.retryAt = now.Add(delay)
	g.probeUntil = time.Time{}
	g.lastErr = err

	g.log.Warn("instance creation failed, backing off", "failures", g.failures, "for", delay, "error", err)
}

// succeed снимает бэкоф: сервер поднялся, облако снова выдаёт машины.
func (g *InstanceGroup) succeed() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.failures > 0 {
		g.log.Info("instance created, backoff reset", "failures", g.failures)
	}
	g.failures = 0
	g.retryAt = time.Time{}
	g.probeUntil = time.Time{}
	g.lastErr = nil
}

// createInstance перебирает варианты размещения по порядку и переходит к
// следующему при любой ошибке, включая отсутствие образа в зоне: авария зоны
// приходит под разными кодами, по коду её от ошибки конфигурации не отличить.
// Ошибка конфигурации повторится во всех вариантах и вернётся вместе с ними.
func (g *InstanceGroup) createInstance(ctx context.Context) (string, Placement, error) {
	var errs []error

	candidates := g.orderedPlacements()
	for i, p := range candidates {
		// образ по имени ищется в зоне размещения: в соседней его может не быть
		imageID := g.ImageID
		if g.ImageName != "" {
			var err error
			if imageID, err = g.client.LatestImageByName(ctx, g.ImageName, p.AvailabilityZone); err != nil {
				errs = append(errs, fmt.Errorf("zone %s: could not resolve image %q: %w", p.AvailabilityZone, g.ImageName, err))
				if ctx.Err() != nil {
					break
				}
				g.deferPlacement(p)
				if i < len(candidates)-1 {
					g.log.Warn("no image in zone, trying next placement", "availability_zone", p.AvailabilityZone, "image_name", g.ImageName, "error", err)
				}
				continue
			}
		}

		id, err := g.client.CreateInstance(ctx, selectelapi.CreateInstanceRequest{
			// имя новое на каждую попытку, чтобы порт и сервер не путались
			Name:              g.Name + "-" + randomSuffix(),
			Metadata:          g.instanceMetadata(),
			Tags:              g.instanceTags(),
			AvailabilityZone:  p.AvailabilityZone,
			FlavorID:          g.flavorIDs[p.Flavor],
			ImageID:           imageID,
			VolumeType:        volumeType(g.VolumeType, p.AvailabilityZone),
			DiskSizeGB:        g.DiskSizeGB,
			NetworkID:         g.NetworkID,
			SubnetID:          g.SubnetID,
			SecurityGroupIDs:  g.SecurityGroupIDs,
			FloatingNetworkID: g.FloatingNetworkID,
			KeyName:           g.keyName,
			UserData:          g.UserData,
			Group:             g.Name,
		})
		if err == nil {
			return id, p, nil
		}

		errs = append(errs, fmt.Errorf("zone %s flavor %s: %w", p.AvailabilityZone, p.Flavor, err))

		// отменённый запрос раннера — не отказ размещения
		if ctx.Err() != nil {
			break
		}
		g.deferPlacement(p)

		if i < len(candidates)-1 {
			g.log.Warn("placement failed, trying next placement", "availability_zone", p.AvailabilityZone, "flavor", p.Flavor, "error", err)
		}
	}

	return "", Placement{}, fmt.Errorf("could not create instance: %w", errors.Join(errs...))
}

// deferPlacement отправляет отказавшее размещение в конец очереди на
// placementCooldown.
func (g *InstanceGroup) deferPlacement(p Placement) {
	g.mu.Lock()
	g.exhaustedUntil[p] = g.now().Add(placementCooldown)
	g.mu.Unlock()

	g.log.Warn("placement moved to the end of the list", "availability_zone", p.AvailabilityZone, "flavor", p.Flavor, "for", placementCooldown)
}

// orderedPlacements — размещения по кругу от стартового (см. PlacementStrategy),
// но те, что недавно отказали, идут последними: их пробуем, только если
// остальные отказали.
func (g *InstanceGroup) orderedPlacements() []Placement {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	n := len(g.placements)

	start := 0
	switch g.PlacementStrategy {
	case strategyRoundRobin:
		start = g.nextPlacement % n
		g.nextPlacement = (start + 1) % n
	case strategyRandom:
		start = mrand.IntN(n) //nolint:gosec // выбор зоны, не криптография
	}

	ordered := make([]Placement, 0, n)
	var exhausted []Placement
	for i := range n {
		p := g.placements[(start+i)%n]
		if until, ok := g.exhaustedUntil[p]; ok && now.Before(until) {
			exhausted = append(exhausted, p)
			continue
		}
		delete(g.exhaustedUntil, p)
		ordered = append(ordered, p)
	}

	return append(ordered, exhausted...)
}

func (g *InstanceGroup) instanceMetadata() map[string]string {
	metadata := maps.Clone(g.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	metadata[metadataGroup] = g.Name
	metadata[metadataManagedBy] = NAME
	return metadata
}

func (g *InstanceGroup) instanceTags() []string {
	tags := slices.Clone(g.Tags)
	if g.Preemptible {
		tags = append(tags, tagPreemptible)
	}
	return tags
}

// Decrease при частичном успехе ошибку тоже только логирует, см. Increase:
// неудалённые серверы раннер попросит удалить снова.
func (g *InstanceGroup) Decrease(ctx context.Context, instances []string) ([]string, error) {
	if len(instances) == 0 {
		return nil, nil
	}

	errs := make([]error, len(instances))

	var eg errgroup.Group
	eg.SetLimit(cloudConcurrency)

	for i, id := range instances {
		eg.Go(func() error {
			errs[i] = g.client.DeleteInstance(ctx, id, g.Name)
			return nil
		})
	}
	_ = eg.Wait()

	deleted := make([]string, 0, len(instances))
	for i, id := range instances {
		if errs[i] != nil {
			errs[i] = fmt.Errorf("could not delete instance %s: %w", id, errs[i])
			continue
		}
		deleted = append(deleted, id)
	}

	err := errors.Join(errs...)
	if len(deleted) == 0 {
		return nil, err
	}
	if err != nil {
		g.log.Error("some instances were not deleted", "requested", len(instances), "deleted", len(deleted), "error", err)
	}
	return deleted, nil
}

func (g *InstanceGroup) ConnectInfo(ctx context.Context, id string) (provider.ConnectInfo, error) {
	info := provider.ConnectInfo{ConnectorConfig: g.settings.ConnectorConfig}

	instance, err := g.client.GetInstance(ctx, id)
	if err != nil {
		return info, fmt.Errorf("could not get instance: %w", err)
	}

	info.ID = id
	info.InternalAddr = instance.InternalIP
	info.ExternalAddr = instance.ExternalIP

	return info, nil
}

func (g *InstanceGroup) Heartbeat(_ context.Context, _ string) error {
	return nil
}

func (g *InstanceGroup) Suspend(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Resume(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Shutdown(ctx context.Context) error {
	if g.client == nil || g.keyName == "" {
		return nil
	}
	// ключ уже лежит в созданных серверах, keypair для них не нужна
	return g.client.DeleteKeypair(ctx, g.keyName)
}

func randomSuffix() string {
	b := make([]byte, 4)
	// crypto/rand.Read с Go 1.24 не возвращает ошибку
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
