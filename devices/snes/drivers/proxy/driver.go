package proxy

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"sni/cmd/sni/config"
	"sni/devices"
	"sni/protos/sni"
	"sni/util"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const driverName = "proxy"

var (
	logDetector = false
	driver      *Driver
)

// deviceQuery is the query-string key on a local proxy:// URI that carries the
// url-encoded URI of the device as reported by the remote SNI instance.
const deviceQueryKey = "device"

// Driver re-exposes devices found on remote SNI-compatible gRPC servers as if
// they were local devices. Each configured remote host is dialed over the SNI
// gRPC protocol; its ListDevices result is surfaced through Detect so that all
// local SNI clients (gRPC and usb2snes) can transparently use remote devices.
type Driver struct {
	container devices.DeviceContainer

	// remote SNI gRPC endpoints (host:port) to proxy:
	hosts []string

	// cached gRPC connections keyed by host:port:
	connsMu sync.Mutex
	conns   map[string]*grpc.ClientConn
}

func NewDriver(hosts []string) *Driver {
	d := &Driver{
		hosts: hosts,
		conns: make(map[string]*grpc.ClientConn),
	}
	d.container = devices.NewDeviceDriverContainer(d.openDevice)
	return d
}

func (d *Driver) DisplayOrder() int { return 5 }

func (d *Driver) DisplayName() string { return "Proxy" }

func (d *Driver) DisplayDescription() string {
	return "Proxy devices from a remote SNI instance"
}

func (d *Driver) Kind() string { return driverName }

// HasCapabilities is permissive at the driver level because capabilities vary
// per remote device. Per-device capability checks are enforced by the local
// gRPC services against the capabilities reported in Detect.
func (d *Driver) HasCapabilities(capabilities ...sni.DeviceCapability) (bool, error) {
	return true, nil
}

// conn returns a cached gRPC client connection to the given remote host,
// dialing lazily on first use. Connections are reused across detect cycles and
// devices targeting the same remote host.
func (d *Driver) conn(host string) (*grpc.ClientConn, error) {
	d.connsMu.Lock()
	defer d.connsMu.Unlock()

	if cc, ok := d.conns[host]; ok {
		return cc, nil
	}

	cc, err := grpc.NewClient(
		host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, err
	}
	d.conns[host] = cc
	return cc, nil
}

// makeUri builds the local proxy:// URI that uniquely identifies a remote
// device. The remote host:port becomes the URI host and the remote device URI
// is url-encoded into the `device` query parameter.
func makeUri(host string, remoteDeviceUri string) url.URL {
	q := url.Values{}
	q.Set(deviceQueryKey, remoteDeviceUri)
	return url.URL{
		Scheme:   driverName,
		Host:     host,
		RawQuery: q.Encode(),
	}
}

// parseUri extracts the remote host:port and remote device URI from a local
// proxy:// URI produced by makeUri.
func parseUri(uri *url.URL) (host string, remoteDeviceUri string, err error) {
	host = uri.Host
	if host == "" {
		err = fmt.Errorf("proxy: uri missing remote host")
		return
	}
	remoteDeviceUri = uri.Query().Get(deviceQueryKey)
	if remoteDeviceUri == "" {
		err = fmt.Errorf("proxy: uri missing '%s' query parameter", deviceQueryKey)
		return
	}
	return
}

func (d *Driver) Detect() (devs []devices.DeviceDescriptor, derr error) {
	devicesLock := sync.Mutex{}
	devs = make([]devices.DeviceDescriptor, 0, len(d.hosts))

	wg := sync.WaitGroup{}
	wg.Add(len(d.hosts))
	for _, host := range d.hosts {
		// query each remote host in parallel:
		go func(host string) {
			defer util.Recover()
			defer wg.Done()

			cc, err := d.conn(host)
			if err != nil {
				if logDetector {
					log.Printf("proxy: detect: dial '%s': %v\n", host, err)
				}
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
			defer cancel()

			rsp, err := sni.NewDevicesClient(cc).ListDevices(ctx, &sni.DevicesRequest{})
			if err != nil {
				if logDetector {
					log.Printf("proxy: detect: '%s' ListDevices: %v\n", host, err)
				}
				return
			}

			for _, rd := range rsp.GetDevices() {
				// guard against proxying ourselves into an infinite loop:
				if rd.GetKind() == driverName {
					if logDetector {
						log.Printf("proxy: detect: '%s' reported a proxy device; skipping to avoid loopback\n", host)
					}
					continue
				}

				descriptor := devices.DeviceDescriptor{
					Uri:                 makeUri(host, rd.GetUri()),
					DisplayName:         fmt.Sprintf("%s (proxy %s)", rd.GetDisplayName(), host),
					Kind:                d.Kind(),
					Capabilities:        rd.GetCapabilities(),
					DefaultAddressSpace: rd.GetDefaultAddressSpace(),
					System:              "snes",
				}

				devicesLock.Lock()
				devs = append(devs, descriptor)
				devicesLock.Unlock()
			}
		}(host)
	}
	wg.Wait()

	derr = nil
	return
}

func (d *Driver) DeviceKey(uri *url.URL) string {
	// the full proxy URI (remote host + remote device uri) uniquely identifies
	// the proxied device:
	return uri.String()
}

func (d *Driver) Device(uri *url.URL) devices.AutoCloseableDevice {
	return devices.NewAutoCloseableDevice(d.container, uri, d.DeviceKey(uri))
}

func (d *Driver) openDevice(uri *url.URL) (q devices.Device, err error) {
	host, remoteDeviceUri, err := parseUri(uri)
	if err != nil {
		return nil, err
	}

	cc, err := d.conn(host)
	if err != nil {
		return nil, err
	}

	return newDevice(cc, host, remoteDeviceUri), nil
}

func (d *Driver) DisconnectAll() {
	for _, deviceKey := range d.container.AllDeviceKeys() {
		device, ok := d.container.GetDevice(deviceKey)
		if ok {
			log.Printf("%s: disconnecting device '%s'\n", driverName, deviceKey)
			_ = device.Close()
			d.container.DeleteDevice(deviceKey)
		}
	}
}

func DriverInit() {
	if config.Config.GetBool("proxy_disable") {
		log.Printf("proxy: disabling proxy snes driver\n")
		return
	}

	// comma-delimited list of remote SNI gRPC host:port pairs (from config or
	// the SNI_PROXY_HOSTS env var); empty by default so the driver is inert
	// unless explicitly configured:
	hostsStr := strings.TrimSpace(config.Config.GetString("proxy_hosts"))
	if hostsStr == "" {
		// no remote hosts configured; nothing to proxy:
		return
	}

	hosts := make([]string, 0, 4)
	for _, host := range strings.Split(hostsStr, ",") {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		hosts = append(hosts, host)
	}
	if len(hosts) == 0 {
		return
	}

	if config.Config.GetBool("proxy_detect_log") {
		logDetector = true
		log.Printf("proxy: enabling proxy detector logging")
	}

	log.Printf("proxy: proxying remote SNI hosts: %s\n", strings.Join(hosts, ", "))

	driver = NewDriver(hosts)
	devices.Register(driverName, driver)
}
