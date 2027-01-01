package govee

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lightwave/internal/color"

	"golang.org/x/net/ipv4"
)

const (
	ScanPort    = 4001
	ListenPort  = 4002
	ControlPort = 4003
)

var multicastIP = net.IPv4(239, 255, 255, 250)

type lanMsg struct {
	Msg struct {
		Cmd  string          `json:"cmd"`
		Data json.RawMessage `json:"data"`
	} `json:"msg"`
}

type scanData struct {
	IP     string `json:"ip"`
	Device string `json:"device"`
	SKU    string `json:"sku"`
}

// DevStatus is a device's reply to a devStatus query.
type DevStatus struct {
	IP         string
	On         bool
	Brightness int
}

type devStatusData struct {
	OnOff      int `json:"onOff"`
	Brightness int `json:"brightness"`
}

type UDP struct {
	mu       sync.Mutex
	listen   *net.UDPConn
	seen     map[string]Device
	onDev    func(Device)
	onStat   func(DevStatus)
	statuses map[string]DevStatus
}

// OnStatus registers a callback for devStatus replies. Safe to call before Start.
func (u *UDP) OnStatus(f func(DevStatus)) {
	u.mu.Lock()
	u.onStat = f
	u.mu.Unlock()
}

// Status returns the last known status for an IP, if one has been received.
func (u *UDP) Status(ip string) (DevStatus, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	s, ok := u.statuses[ip]
	return s, ok
}

func NewUDP() *UDP {
	return &UDP{seen: map[string]Device{}, statuses: map[string]DevStatus{}}
}

func (u *UDP) Start(onDevice func(Device)) error {
	u.onDev = onDevice
	addr := &net.UDPAddr{IP: net.IPv4zero, Port: ListenPort}
	c, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return fmt.Errorf("govee udp listen :%d: %w", ListenPort, err)
	}
	u.listen = c
	u.joinMulticast(c)
	go u.readLoop()
	return nil
}

// joinMulticast subscribes the listen socket to the Govee discovery group on
// every multicast-capable interface. Without an explicit IP_ADD_MEMBERSHIP the
// kernel drops group traffic, so devices that answer a scan by multicast are
// never seen. Devices that answer by unicast still arrive without this, which
// is why the omission can look like "some lights are simply LAN dark".
func (u *UDP) joinMulticast(c *net.UDPConn) {
	p := ipv4.NewPacketConn(c)
	group := &net.UDPAddr{IP: multicastIP}
	ifaces, err := net.Interfaces()
	if err != nil {
		if err := p.JoinGroup(nil, group); err != nil {
			log.Printf("govee: multicast join (default iface): %v", err)
		}
		return
	}
	joined := 0
	for i := range ifaces {
		ifi := ifaces[i]
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 {
			continue
		}
		if err := p.JoinGroup(&ifi, group); err != nil {
			continue
		}
		joined++
	}
	if joined == 0 {
		if err := p.JoinGroup(nil, group); err != nil {
			log.Printf("govee: multicast join failed on all interfaces: %v", err)
			return
		}
		joined = 1
	}
	log.Printf("govee: joined %s on %d interface(s)", multicastIP, joined)
}

func (u *UDP) Close() {
	if u.listen != nil {
		_ = u.listen.Close()
	}
	ctrlMu.Lock()
	conn := ctrlConn
	ctrlConn = nil
	ctrlClosed = true
	ctrlMu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (u *UDP) readLoop() {
	if u.listen == nil {
		return
	}
	buf := make([]byte, 4096)
	for {
		n, addr, err := u.listen.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// A network going away can fail one read. Giving up here would
			// leave every lamp's state frozen until Lightwave restarts.
			log.Printf("govee: lan read: %v", err)
			time.Sleep(time.Second)
			continue
		}
		src := ""
		if addr != nil {
			src = addr.IP.String()
		}
		// handle runs synchronously and json.Unmarshal copies whatever it
		// keeps, so the read buffer can be reused as-is: copying every
		// packet here was one allocation per status reply for nothing.
		func(raw []byte, from string) {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("govee: scan parse recovered: %v", r)
				}
			}()
			u.handle(raw, from)
		}(buf[:n], src)
	}
}

func (u *UDP) handle(raw []byte, from string) {
	var msg lanMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	if msg.Msg.Cmd == "devStatus" {
		var st devStatusData
		if err := json.Unmarshal(msg.Msg.Data, &st); err != nil || from == "" {
			return
		}
		s := DevStatus{IP: from, On: st.OnOff == 1, Brightness: st.Brightness}
		u.mu.Lock()
		u.statuses[from] = s
		cb := u.onStat
		u.mu.Unlock()
		if cb != nil {
			cb(s)
		}
		return
	}
	if msg.Msg.Cmd != "scan" {
		return
	}
	var data scanData
	if err := json.Unmarshal(msg.Msg.Data, &data); err != nil {
		return
	}
	// A LAN scan reply carries no friendly name — only the SKU. Leaving Name
	// empty keeps the cloud-provided name (e.g. "Bedroom Lamp") from
	// being overwritten with a model number by Merge.
	d := Device{
		ID:     NormalizeID(data.Device),
		Model:  data.SKU,
		IP:     data.IP,
		Online: data.IP != "",
	}
	if d.ID == "" {
		return
	}
	u.mu.Lock()
	u.seen[d.ID] = d
	u.mu.Unlock()
	if u.onDev != nil {
		u.onDev(d)
	}
}

// SeenIP reports whether any device has answered on this IP this run — a LAN
// scan reply or a devStatus. An IP that has never answered is no evidence of
// a working LAN path (some models hold a WiFi address yet have no LAN API).
func (u *UDP) SeenIP(ip string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.statuses[ip]; ok {
		return true
	}
	for _, d := range u.seen {
		if d.IP == ip {
			return true
		}
	}
	return false
}

func (u *UDP) Devices() []Device {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]Device, 0, len(u.seen))
	for _, d := range u.seen {
		out = append(out, d)
	}
	return out
}

func (u *UDP) Scan() error {
	payload := []byte(`{"msg":{"cmd":"scan","data":{"account_topic":"reserve"}}}`)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))

	targets := []*net.UDPAddr{
		{IP: multicastIP, Port: ScanPort},
		{IP: net.IPv4bcast, Port: ScanPort},
	}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				ipnet, ok := a.(*net.IPNet)
				if !ok || ipnet.IP.To4() == nil {
					continue
				}
				bcast := broadcast(ipnet)
				if bcast != nil {
					targets = append(targets, &net.UDPAddr{IP: bcast, Port: ScanPort})
				}
			}
		}
	}

	var last error
	for _, t := range targets {
		if _, err := conn.WriteToUDP(payload, t); err != nil {
			last = err
		}
	}
	return last
}

func broadcast(n *net.IPNet) net.IP {
	ip := n.IP.To4()
	mask := n.Mask
	if ip == nil || len(mask) != 4 {
		return nil
	}
	out := make(net.IP, 4)
	for i := 0; i < 4; i++ {
		out[i] = ip[i] | ^mask[i]
	}
	return out
}

// QueryStatus asks a device for its current power/brightness. The reply
// arrives asynchronously on the :4002 listener.
func QueryStatus(ip string) error {
	if IsBLE(ip) {
		// The heartbeat doubles as a power query; the reply arrives through
		// OnBLEStatus.
		return bleSend(ip, blePacketKeepAlive())
	}
	return sendControl(ip, `{"msg":{"cmd":"devStatus","data":{}}}`)
}

func SendTurn(ip string, on bool) error {
	if IsBLE(ip) {
		pkt := blePacketPower(on)
		log.Printf("govee ble: turn %v %s pkt=% x", on, ip, pkt)
		_ = bleSend(ip, blePacketKeepAlive())
		if err := bleSend(ip, pkt); err != nil {
			return err
		}
		// Classic bulbs (H6001) routinely ignore the first power frame after
		// connect; a second copy is what Govee's own app sends.
		if IsClassicBulb(ModelOf(ip)) {
			return bleSend(ip, pkt)
		}
		return nil
	}
	v := 0
	if on {
		v = 1
	}
	return sendControl(ip, fmt.Sprintf(`{"msg":{"cmd":"turn","data":{"value":%d}}}`, v))
}

// SendBrightness sends a Govee LAN brightness command.
// Official LAN payloads are integers 1–100. A request at or below 0 is sent as
// 1 — the dimmest the protocol allows — rather than switching the lamp off:
// the slider is a dimmer, and reaching the bottom of its travel should not
// power the light down.
func SendBrightness(ip string, percent int) error {
	if strings.TrimSpace(ip) == "" {
		return nil
	}
	if percent < 1 {
		percent = 1
	}
	if percent > 100 {
		percent = 100
	}
	// Where the next ramp starts. Kept here, not by the ramp alone, so a level
	// set by a paint or by lighting a pad counts: a ramp from an older, brighter
	// level would flash the lamp on its way.
	lastBright.Store(ip, percent)
	if IsBLE(ip) {
		if IsClassicBulb(ModelOf(ip)) {
			return bleSend(ip, blePacketBrightness255(percent))
		}
		return bleSend(ip, blePacketBrightness(percent))
	}
	return sendControl(ip, fmt.Sprintf(`{"msg":{"cmd":"brightness","data":{"value":%d}}}`, percent))
}

// ApplyPoolBrightness dims ignited lamps to the same percent. percent 0 is
// sent as 1% — Govee brightness 0 is power-off. This path never sends
// turn-off or RGB 0,0,0; extinguish is SendTurn(false) from the pad/all-off
// handlers only.
func ApplyPoolBrightness(ips []string, percent int, turnOn bool) {
	targets := make(map[string]int, len(ips))
	for _, ip := range ips {
		targets[ip] = percent
	}
	ApplyPoolBrightnessMap(targets, turnOn)
}

// ApplyPoolBrightnessMap dims each lamp to its own target percent, so a lamp
// with a brightness trim can land somewhere other than the rest of the pool
// while still moving in lockstep with them. Same power/ramping rules as
// ApplyPoolBrightness, applied per lamp.
func ApplyPoolBrightnessMap(targets map[string]int, turnOn bool) {
	type ramp struct {
		ip       string
		from, to int
		steps    int
	}
	ramps := make([]ramp, 0, len(targets))
	for ip, percent := range targets {
		if strings.TrimSpace(ip) == "" {
			continue
		}
		percent = max(1, min(100, percent))
		if turnOn {
			guardSend(ip, func() { _ = SendTurn(ip, true) })
		}
		from := percent
		if v, ok := lastBright.Load(ip); ok {
			from = v.(int)
		}
		from = max(1, from)
		steps := 1
		delta := percent - from
		if delta < 0 {
			delta = -delta
		}
		if !turnOn && delta > 12 {
			steps = 4
		}
		ramps = append(ramps, ramp{ip: ip, from: from, to: percent, steps: steps})
	}
	// Every lamp takes step i before any takes step i+1, so the pool moves
	// together and the whole change takes 60ms however many lamps there are.
	// One ramp after another made a nine-lamp room take over half a second.
	maxSteps := 0
	for _, r := range ramps {
		maxSteps = max(maxSteps, r.steps)
	}
	for i := 1; i <= maxSteps; i++ {
		for _, r := range ramps {
			if i > r.steps {
				continue
			}
			v := max(1, r.from+(r.to-r.from)*i/r.steps)
			guardSend(r.ip, func() { _ = SendBrightness(r.ip, v) })
		}
		if i < maxSteps {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// guardSend runs one write, so a panic in one lamp's send does not stop the
// rest of the pool from being written.
func guardSend(ip string, send func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("govee: brightness send recovered (%s): %v", ip, r)
		}
	}()
	send()
}

var lastBright sync.Map

func SendColor(ip string, r, g, b, kelvin int) error {
	if strings.TrimSpace(ip) == "" {
		return nil
	}
	r, g, b = clampByte(r), clampByte(g), clampByte(b)
	if IsBLE(ip) {
		return sendBLEColor(ip, r, g, b, kelvin)
	}
	return sendLANColor(ip, r, g, b, kelvin)
}

func clampByte(v int) int {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

func sendBLEColor(ip string, r, g, b, kelvin int) error {
	model := ModelOf(ip)
	// Classic bulbs (H6001): 0x02 RGB and 0x0b RGBWW only. The RGBIC
	// segment opcode 0x15 is a different mode on these lamps — sending it
	// after 0x02 can leave them stuck on one colour.
	if IsClassicBulb(model) {
		err := bleSend(ip, blePacketColorLegacy(r, g, b))
		if e := bleSend(ip, blePacketColorRGBWW(r, g, b, 0, 0)); err == nil {
			err = e
		}
		return err
	}
	if IsRGBIC(model) {
		err := bleSend(ip, blePacketColorLegacy(r, g, b))
		if e := bleSend(ip, blePacketColorSegment(r, g, b)); err == nil {
			err = e
		}
		return err
	}
	// Unknown SKU: stay classic-safe. 0x15 after 0x02 can leave H6001 stuck,
	// and RGBIC strips in the pad map always have a remembered SKU.
	err := bleSend(ip, blePacketColorLegacy(r, g, b))
	if e := bleSend(ip, blePacketColorRGBWW(r, g, b, 0, 0)); err == nil {
		err = e
	}
	_ = kelvin // BLE has no colour-temperature opcode on this path; RGB carries the scene.
	return err
}

func sendLANColor(ip string, r, g, b, kelvin int) error {
	// UDP WriteToUDP succeeding is not an ACK. Older firmware speaks `color`
	// and ignores `colorwc`; newer firmware is the reverse. Send both.
	k := 0
	if kelvin > 0 {
		k = kelvin
	}
	err := sendControl(ip, fmt.Sprintf(
		`{"msg":{"cmd":"colorwc","data":{"color":{"r":%d,"g":%d,"b":%d},"colorTemInKelvin":%d}}}`,
		r, g, b, k,
	))
	if e := sendControl(ip, fmt.Sprintf(
		`{"msg":{"cmd":"color","data":{"r":%d,"g":%d,"b":%d}}}`,
		r, g, b,
	)); err == nil {
		err = e
	}
	// A LAN RGBIC lamp latches the per-zone ramp SendGradient wrote: the two
	// whole-lamp commands above do not clear it, so leaving gradient mode
	// would keep showing the old bands. Overwrite every zone with this one
	// colour. Only meaningful on segment-capable models, and only for RGB —
	// a Kelvin white is not expressible as a segment colour, and the
	// whole-lamp colorwc above already lit the white diodes.
	if kelvin <= 0 && SupportsSegments(ModelOf(ip)) {
		if e := sendPtReal(ip, [][]byte{blePacketColorSegment(r, g, b)}); err == nil {
			err = e
		}
	}
	return err
}

// SendFrontWarmth sets the white temperature of a lamp's front light and
// nothing else. The lamp takes the Kelvin and ignores the colour beside it,
// so callers that want the colour LEDs kept as they were repaint them after.
func SendFrontWarmth(ip string, kelvin int) error {
	if strings.TrimSpace(ip) == "" || IsBLE(ip) || kelvin <= 0 {
		return nil
	}
	return sendControl(ip, fmt.Sprintf(
		`{"msg":{"cmd":"colorwc","data":{"color":{"r":0,"g":0,"b":0},"colorTemInKelvin":%d}}}`,
		kelvin,
	))
}

// SendGradient paints a multi-colour ramp across an RGBIC strip's zones.
// Single-zone lamps (H6001 and kin) cannot show more than one colour: they
// receive the ramp's middle swatch as a solid via SendColor.
func SendGradient(ip string, cols []color.RGBK) error {
	if len(cols) == 0 || strings.TrimSpace(ip) == "" {
		return nil
	}
	mid := cols[len(cols)/2]
	model := ModelOf(ip)
	if !SupportsSegments(model) {
		return SendColor(ip, mid.R, mid.G, mid.B, 0)
	}
	if IsBLE(ip) {
		// Segment writes only. A preceding 0x02 whole-lamp colour puts some
		// RGBIC firmware into solid mode so the 0x15 bands never show.
		var err error
		for i, mask := range bleSegmentMasks(len(cols)) {
			c := cols[i]
			if e := bleSend(ip, blePacketColorSegmentMask(c.R, c.G, c.B, mask)); err == nil {
				err = e
			}
		}
		return err
	}
	// LAN RGBIC (strips and Lyra floor lamps): ptReal carries the BLE
	// segment frames as base64. Do not follow with color/colorwc — that
	// overwrites the ramp with one solid colour.
	var pkts [][]byte
	for i, mask := range bleSegmentMasks(len(cols)) {
		c := cols[i]
		pkts = append(pkts, blePacketColorSegmentMask(c.R, c.G, c.B, mask))
	}
	return sendPtReal(ip, pkts)
}

func sendPtReal(ip string, pkts [][]byte) error {
	if len(pkts) == 0 {
		return nil
	}
	parts := make([]string, 0, len(pkts))
	for _, p := range pkts {
		parts = append(parts, `"`+base64.StdEncoding.EncodeToString(p)+`"`)
	}
	return sendControl(ip, fmt.Sprintf(
		`{"msg":{"cmd":"ptReal","data":{"command":[%s]}}}`,
		strings.Join(parts, ","),
	))
}

var (
	ctrlMu     sync.Mutex
	ctrlConn   *net.UDPConn
	ctrlClosed bool
)

// errShuttingDown reports a send issued after Close. Slider traffic is
// fire-and-forget, so callers ignore it rather than reopening a socket that
// shutdown just tore down.
var errShuttingDown = fmt.Errorf("govee: control socket closed")

func controlConn() (*net.UDPConn, error) {
	ctrlMu.Lock()
	defer ctrlMu.Unlock()
	if ctrlClosed {
		return nil, errShuttingDown
	}
	if ctrlConn != nil {
		return ctrlConn, nil
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, err
	}
	ctrlConn = c
	return c, nil
}

// testControlSink, when set, captures LAN payloads instead of writing UDP.
// Atomic because a test swaps it while timers (scene settles) may be sending.
var testControlSink atomic.Pointer[func(ip, payload string)]

// SetTestControlSink redirects LAN control writes to f instead of the network.
// Exported so tests outside this package (the paint path lives in main) can
// assert on what a scene actually sends. Passing nil restores real UDP.
func SetTestControlSink(f func(ip, payload string)) {
	if f == nil {
		testControlSink.Store(nil)
		return
	}
	testControlSink.Store(&f)
}

func sendControl(ip, payload string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("udp send panic: %v", r)
		}
	}()
	ip = strings.TrimSpace(ip)
	if ip == "" || IsBLE(ip) {
		return nil
	}
	if sink := testControlSink.Load(); sink != nil {
		(*sink)(ip, payload)
		return nil
	}
	raddr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(ip, fmt.Sprintf("%d", ControlPort)))
	if err != nil {
		return err
	}
	conn, err := controlConn()
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(400 * time.Millisecond))
	_, err = conn.WriteToUDP([]byte(payload), raddr)
	return err
}
