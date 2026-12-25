package selectelapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/keypairs"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/external"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/extensions/layer3/floatingips"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/networks"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
	"github.com/gophercloud/gophercloud/v2/pagination"
)

const (
	// 2.72 — минимум, с которым Selectel принимает тег preemptible; теги при
	// создании и fault в ответе есть и раньше
	computeMicroversion = "2.72"

	listPageSize = 1000

	// Предел на один HTTP-запрос: цикл раннера однопоточный, и зависшее
	// соединение остановило бы его совсем.
	requestTimeout = 60 * time.Second
	// сколько даём на уборку порта и адреса после неудачного создания
	cleanupTimeout = 30 * time.Second

	// префикс приватных флейворов, которые создаёт плагин
	customFlavorPrefix = "fleeting-"
)

// Auth — сервисный пользователь Selectel и проект, в который он входит.
type Auth struct {
	AuthURL string
	// AccountID — номер аккаунта Selectel, он же домен пользователя в Keystone.
	AccountID string
	Username  string
	Password  string
	ProjectID string
	// Region — пул (ru-9, ru-7, ...): по нему выбираются адреса сервисов из
	// каталога Keystone.
	Region string
}

type openStack struct {
	compute *gophercloud.ServiceClient
	network *gophercloud.ServiceClient
	image   *gophercloud.ServiceClient

	pageSize int
}

func NewOpenStack(ctx context.Context, auth Auth) (Cloud, error) {
	return newOpenStack(ctx, auth)
}

func newOpenStack(ctx context.Context, auth Auth) (*openStack, error) {
	// не AuthenticatedClient: таймаут должен действовать уже на логин
	provider, err := openstack.NewClient(auth.AuthURL)
	if err != nil {
		return nil, fmt.Errorf("invalid auth_url: %w", err)
	}
	provider.HTTPClient.Timeout = requestTimeout

	err = openstack.Authenticate(ctx, provider, gophercloud.AuthOptions{
		IdentityEndpoint: auth.AuthURL,
		Username:         auth.Username,
		Password:         auth.Password,
		DomainName:       auth.AccountID,
		// токен живёт сутки, раннер — дольше
		AllowReauth: true,
		Scope: &gophercloud.AuthScope{
			ProjectID: auth.ProjectID,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("could not authenticate in selectel keystone: %w", err)
	}

	endpoint := gophercloud.EndpointOpts{Region: auth.Region}

	compute, err := openstack.NewComputeV2(provider, endpoint)
	if err != nil {
		return nil, fmt.Errorf("could not find compute endpoint in region %s: %w", auth.Region, err)
	}
	compute.Microversion = computeMicroversion

	network, err := openstack.NewNetworkV2(provider, endpoint)
	if err != nil {
		return nil, fmt.Errorf("could not find network endpoint in region %s: %w", auth.Region, err)
	}

	image, err := openstack.NewImageV2(provider, endpoint)
	if err != nil {
		return nil, fmt.Errorf("could not find image endpoint in region %s: %w", auth.Region, err)
	}

	return &openStack{
		compute:  compute,
		network:  network,
		image:    image,
		pageSize: listPageSize,
	}, nil
}

func (c *openStack) ListInstances(ctx context.Context, prefix string) ([]Instance, error) {
	var result []Instance

	// name в Nova — регулярное выражение
	opts := servers.ListOpts{Name: "^" + regexp.QuoteMeta(prefix), Limit: c.pageSize}
	err := servers.List(c.compute, opts).EachPage(ctx, func(_ context.Context, page pagination.Page) (bool, error) {
		list, err := servers.ExtractServers(page)
		if err != nil {
			return false, err
		}
		for i := range list {
			result = append(result, fromServer(&list[i]))
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (c *openStack) GetInstance(ctx context.Context, id string) (*Instance, error) {
	server, err := servers.Get(ctx, c.compute, id).Extract()
	if err != nil {
		return nil, err
	}

	result := fromServer(server)
	return &result, nil
}

func (c *openStack) CreateInstance(ctx context.Context, req CreateInstanceRequest) (string, error) {
	port, fip, err := c.createPort(ctx, req)
	if err != nil {
		return "", err
	}

	server, err := c.createServer(ctx, req, port.ID)
	if err != nil {
		// сервер не принят — порт и адрес никому не нужны
		return "", errors.Join(err, c.cleanupPort(ctx, port.ID, fip))
	}

	return server.ID, nil
}

// cleanupPort убирает порт и адрес после неудачного создания. Отмена запроса
// уборку не прерывает: она часто и есть причина неудачи.
func (c *openStack) cleanupPort(ctx context.Context, portID string, fip *floatingips.FloatingIP) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	if err := c.deletePortAndAddress(ctx, portID, fip); err != nil {
		return fmt.Errorf("could not clean up port %s: %w", portID, err)
	}
	return nil
}

// createPort заводит порт заранее, а не отдаёт это Nova: так floating IP
// привязывается сразу и адрес известен до старта сервера, а группы
// безопасности задаются по ID.
func (c *openStack) createPort(ctx context.Context, req CreateInstanceRequest) (*ports.Port, *floatingips.FloatingIP, error) {
	opts := ports.CreateOpts{
		NetworkID:   req.NetworkID,
		Name:        req.Name,
		Description: groupMarker(req.Group),
	}
	if req.SubnetID != "" {
		opts.FixedIPs = []ports.IP{{SubnetID: req.SubnetID}}
	}
	if len(req.SecurityGroupIDs) > 0 {
		opts.SecurityGroups = &req.SecurityGroupIDs
	}

	port, err := ports.Create(ctx, c.network, opts).Extract()
	if err != nil {
		return nil, nil, fmt.Errorf("could not create port: %w", err)
	}

	if req.FloatingNetworkID == "" {
		return port, nil, nil
	}

	fip, err := floatingips.Create(ctx, c.network, floatingips.CreateOpts{
		FloatingNetworkID: req.FloatingNetworkID,
		PortID:            port.ID,
		Description:       groupMarker(req.Group),
	}).Extract()
	if err != nil {
		err = fmt.Errorf("could not create floating ip: %w", err)
		return nil, nil, errors.Join(err, c.cleanupPort(ctx, port.ID, nil))
	}

	return port, fip, nil
}

func (c *openStack) createServer(ctx context.Context, req CreateInstanceRequest, portID string) (*servers.Server, error) {
	opts := servers.CreateOpts{
		Name:             req.Name,
		FlavorRef:        req.FlavorID,
		AvailabilityZone: req.AvailabilityZone,
		Metadata:         req.Metadata,
		Tags:             req.Tags,
		Networks:         []servers.Network{{Port: portID}},
		BlockDevice: []servers.BlockDevice{{
			SourceType:          servers.SourceImage,
			UUID:                req.ImageID,
			DestinationType:     servers.DestinationVolume,
			VolumeSize:          req.DiskSizeGB,
			VolumeType:          req.VolumeType,
			BootIndex:           0,
			DeleteOnTermination: true,
		}},
	}
	if req.UserData != "" {
		// gophercloud сам кодирует в base64
		opts.UserData = []byte(req.UserData)
	}

	var builder servers.CreateOptsBuilder = opts
	if req.KeyName != "" {
		builder = keypairs.CreateOptsExt{CreateOptsBuilder: opts, KeyName: req.KeyName}
	}

	server, err := servers.Create(ctx, c.compute, builder, nil).Extract()
	if err != nil {
		return nil, fmt.Errorf("could not create server: %w", err)
	}
	return server, nil
}

func (c *openStack) DeleteInstance(ctx context.Context, id, group string) error {
	var errs []error

	var name string
	server, err := servers.Get(ctx, c.compute, id).Extract()
	switch {
	case err == nil:
		name = server.Name
	case !gophercloud.ResponseCodeIs(err, http.StatusNotFound):
		errs = append(errs, fmt.Errorf("could not get server: %w", err))
	}

	// порты ищем до удаления: потом Nova отвяжет их от сервера. Сбой Neutron
	// удалению сервера не мешает, порты подберёт CleanupOrphans
	groupPorts, err := c.listGroupPorts(ctx, group)
	if err != nil {
		errs = append(errs, err)
	}

	if err := servers.Delete(ctx, c.compute, id).ExtractErr(); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		errs = append(errs, fmt.Errorf("could not delete server: %w", err))
	}

	for _, port := range groupPorts {
		// device_id Nova ставит, только когда сервер достался хосту: у
		// упавшего с «No valid host» порт находится лишь по имени
		if port.DeviceID != id && (name == "" || port.Name != name) {
			continue
		}
		if err := c.deletePortAndAddress(ctx, port.ID, nil); err != nil {
			errs = append(errs, fmt.Errorf("could not delete port %s: %w", port.ID, err))
		}
	}

	return errors.Join(errs...)
}

func (c *openStack) CleanupOrphans(ctx context.Context, group string, before time.Time) (int, error) {
	var (
		errs    []error
		deleted int
	)

	groupPorts, err := c.listGroupPorts(ctx, group)
	if err != nil {
		return 0, err
	}
	for _, port := range groupPorts {
		if port.DeviceID != "" || !port.CreatedAt.Before(before) {
			continue
		}
		if err := c.deletePortAndAddress(ctx, port.ID, nil); err != nil {
			errs = append(errs, fmt.Errorf("could not delete orphaned port %s: %w", port.ID, err))
			continue
		}
		deleted++
	}

	fips, err := c.listGroupAddresses(ctx, group)
	if err != nil {
		return deleted, errors.Join(append(errs, err)...)
	}
	for _, fip := range fips {
		if fip.PortID != "" || !fip.CreatedAt.Before(before) {
			continue
		}
		if err := floatingips.Delete(ctx, c.network, fip.ID).ExtractErr(); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
			errs = append(errs, fmt.Errorf("could not delete orphaned floating ip %s: %w", fip.ID, err))
			continue
		}
		deleted++
	}

	return deleted, errors.Join(errs...)
}

// deletePortAndAddress удаляет floating IP порта и сам порт; уже удалённые не
// считаются ошибкой. fip — если адрес уже известен, иначе ищется по порту.
func (c *openStack) deletePortAndAddress(ctx context.Context, portID string, fip *floatingips.FloatingIP) error {
	var fips []floatingips.FloatingIP
	if fip != nil {
		fips = []floatingips.FloatingIP{*fip}
	} else {
		pages, err := floatingips.List(c.network, floatingips.ListOpts{PortID: portID}).AllPages(ctx)
		if err != nil {
			return err
		}
		if fips, err = floatingips.ExtractFloatingIPs(pages); err != nil {
			return err
		}
	}

	for _, f := range fips {
		if err := floatingips.Delete(ctx, c.network, f.ID).ExtractErr(); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
			return fmt.Errorf("could not delete floating ip %s: %w", f.ID, err)
		}
	}

	if err := ports.Delete(ctx, c.network, portID).ExtractErr(); err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return err
	}
	return nil
}

// listGroupPorts сверяет description и сама: по этому списку удаляют, а
// Neutron, не знающий фильтра, вернул бы порты всего проекта.
func (c *openStack) listGroupPorts(ctx context.Context, group string) ([]ports.Port, error) {
	pages, err := ports.List(c.network, ports.ListOpts{Description: groupMarker(group)}).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list ports: %w", err)
	}
	list, err := ports.ExtractPorts(pages)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(p ports.Port) bool { return p.Description != groupMarker(group) }), nil
}

// listGroupAddresses сверяет description по той же причине.
func (c *openStack) listGroupAddresses(ctx context.Context, group string) ([]floatingips.FloatingIP, error) {
	pages, err := floatingips.List(c.network, floatingips.ListOpts{Description: groupMarker(group)}).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list floating ips: %w", err)
	}
	list, err := floatingips.ExtractFloatingIPs(pages)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(f floatingips.FloatingIP) bool { return f.Description != groupMarker(group) }), nil
}

func (c *openStack) LatestImageByName(ctx context.Context, name, zone string) (string, error) {
	pages, err := images.List(c.image, images.ListOpts{Name: name, Status: images.ImageStatusActive}).AllPages(ctx)
	if err != nil {
		return "", err
	}
	list, err := images.ExtractImages(pages)
	if err != nil {
		return "", err
	}

	var latest *images.Image
	for i := range list {
		if !inStore(list[i], zone) {
			continue
		}
		if latest == nil || list[i].CreatedAt.After(latest.CreatedAt) {
			latest = &list[i]
		}
	}
	if latest == nil {
		return "", fmt.Errorf("no active image named %q in zone %s", name, zone)
	}
	return latest.ID, nil
}

// inStore — лежит ли образ в сторе зоны. Без поля stores (glance с одним
// стором) образ доступен везде.
func inStore(image images.Image, zone string) bool {
	stores, _ := image.Properties["stores"].(string)
	if stores == "" {
		return true
	}
	for _, store := range strings.Split(stores, ",") {
		if strings.TrimSpace(store) == zone {
			return true
		}
	}
	return false
}

func (c *openStack) listFlavors(ctx context.Context) ([]flavors.Flavor, error) {
	pages, err := flavors.ListDetail(c.compute, flavors.ListOpts{AccessType: flavors.PublicAccess}).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not list flavors: %w", err)
	}
	return flavors.ExtractFlavors(pages)
}

func (c *openStack) FlavorID(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.listFlavors(ctx)
	if err != nil {
		return "", err
	}

	for _, f := range list {
		if f.ID == nameOrID || f.Name == nameOrID {
			return f.ID, nil
		}
	}
	return "", fmt.Errorf("flavor %q not found", nameOrID)
}

// CustomFlavor переиспользует только свои флейворы: публичный с теми же
// vCPU/RAM может оказаться другой линейкой (выделенные ядра, GPU) и другой
// ценой. Имя со случайным хвостом: Nova не даёт повторить имя даже
// удалённого флейвора.
func (c *openStack) CustomFlavor(ctx context.Context, vcpus, ramMB int) (string, error) {
	list, err := c.listFlavors(ctx)
	if err != nil {
		return "", err
	}

	for _, f := range list {
		if strings.HasPrefix(f.Name, customFlavorPrefix) && !f.IsPublic && f.VCPUs == vcpus && f.RAM == ramMB && f.Disk == 0 {
			return f.ID, nil
		}
	}

	disk := 0
	public := false
	flavor, err := flavors.Create(ctx, c.compute, flavors.CreateOpts{
		Name:     fmt.Sprintf("%s%d-%d-%s", customFlavorPrefix, vcpus, ramMB, randomHex()),
		VCPUs:    vcpus,
		RAM:      ramMB,
		Disk:     &disk,
		IsPublic: &public,
	}).Extract()
	if err != nil {
		return "", fmt.Errorf("could not create flavor: %w", err)
	}
	return flavor.ID, nil
}

func (c *openStack) ExternalNetworkID(ctx context.Context) (string, error) {
	yes := true
	pages, err := networks.List(c.network, external.ListOptsExt{
		ListOptsBuilder: networks.ListOpts{},
		External:        &yes,
	}).AllPages(ctx)
	if err != nil {
		return "", fmt.Errorf("could not list external networks: %w", err)
	}
	list, err := networks.ExtractNetworks(pages)
	if err != nil {
		return "", err
	}

	switch len(list) {
	case 0:
		return "", errors.New("no external network in the project")
	case 1:
		return list[0].ID, nil
	default:
		names := make([]string, 0, len(list))
		for _, n := range list {
			names = append(names, n.Name+" ("+n.ID+")")
		}
		return "", fmt.Errorf("several external networks, set floating_network_id: %s", strings.Join(names, ", "))
	}
}

func (c *openStack) CreateKeypair(ctx context.Context, name, publicKey string) error {
	_, err := keypairs.Create(ctx, c.compute, keypairs.CreateOpts{Name: name, PublicKey: publicKey}).Extract()
	if err != nil {
		return fmt.Errorf("could not import keypair %s: %w", name, err)
	}
	return nil
}

func (c *openStack) DeleteKeypair(ctx context.Context, name string) error {
	err := keypairs.Delete(ctx, c.compute, name, nil).ExtractErr()
	if err != nil && !gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return fmt.Errorf("could not delete keypair %s: %w", name, err)
	}
	return nil
}

func groupMarker(group string) string {
	return "fleeting-group=" + group
}

// address — элемент addresses сервера.
type address struct {
	Addr    string
	Version int
	Type    string
}

func fromServer(server *servers.Server) Instance {
	result := Instance{
		ID:       server.ID,
		Name:     server.Name,
		Status:   server.Status,
		Metadata: server.Metadata,
		Fault:    server.Fault.Message,
	}

	var fixed []string
	for _, raw := range server.Addresses {
		list, ok := raw.([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			a := toAddress(item)
			if a.Version != 4 {
				continue
			}
			switch a.Type {
			case "floating":
				if result.ExternalIP == "" {
					result.ExternalIP = a.Addr
				}
			default:
				fixed = append(fixed, a.Addr)
			}
		}
	}

	for _, addr := range fixed {
		ip, err := netip.ParseAddr(addr)
		if err != nil {
			continue
		}
		if ip.IsPrivate() {
			if result.InternalIP == "" {
				result.InternalIP = addr
			}
		} else if result.ExternalIP == "" {
			// порт прямо в публичной подсети
			result.ExternalIP = addr
		}
	}
	if result.InternalIP == "" && len(fixed) > 0 {
		result.InternalIP = fixed[0]
	}

	return result
}

func toAddress(item any) address {
	m, _ := item.(map[string]any)
	a := address{}
	a.Addr, _ = m["addr"].(string)
	if v, ok := m["version"].(float64); ok {
		a.Version = int(v)
	}
	a.Type, _ = m["OS-EXT-IPS:type"].(string)
	return a
}

func randomHex() string {
	b := make([]byte, 4)
	// crypto/rand.Read с Go 1.24 не возвращает ошибку
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
