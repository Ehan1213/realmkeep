package query

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const (
	defaultMinecraftTimeout = 5 * time.Second
	mcProtocolVersion       = 765
	maxSLPPacketBytes       = 4 << 20 // 4 MiB safety cap

	rconTypeResponseValue = int32(0)
	rconTypeExecCommand   = int32(2)
	rconTypeAuthResponse  = int32(2)
	rconTypeAuth          = int32(3)
	maxRCONPacketBytes    = 1 << 20 // 1 MiB safety cap
)

// MinecraftClient queries Minecraft Java servers via Server List Ping (SLP)
// with optional RCON ("list") support as a fallback or primary method.
type MinecraftClient struct {
	Timeout time.Duration
}

var _ core.QueryClient = (*MinecraftClient)(nil)

func (c *MinecraftClient) timeout() time.Duration {
	if c != nil && c.Timeout > 0 {
		return c.Timeout
	}
	return defaultMinecraftTimeout
}

// QueryPlayers queries the Minecraft server using SLP or RCON depending on target metadata.
func (c *MinecraftClient) QueryPlayers(ctx context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	rconPort := strings.TrimSpace(target.Meta["rcon_port"])
	preferRCON := strings.EqualFold(strings.TrimSpace(target.Meta["prefer_rcon"]), "true")

	if preferRCON && rconPort != "" {
		return c.queryRCON(ctx, target, rconPort)
	}

	status, slpErr := c.querySLP(ctx, target)
	if slpErr == nil {
		return status, nil
	}

	if rconPort != "" {
		rconStatus, rconErr := c.queryRCON(ctx, target, rconPort)
		if rconErr == nil {
			return rconStatus, nil
		}
		return nil, fmt.Errorf("minecraft slp failed (%w); rcon fallback failed (%v)", slpErr, rconErr)
	}
	return nil, slpErr
}

func (c *MinecraftClient) querySLP(ctx context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	addr := strings.TrimSpace(target.Address)
	if addr == "" {
		addr = "127.0.0.1"
	}
	port := target.Port
	if port <= 0 {
		port = 25565
	}

	timeout := c.timeout()
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("slp dial: %w", err)
	}
	defer conn.Close()

	if err := applyConnDeadline(ctx, conn, timeout); err != nil {
		return nil, err
	}

	// 1. Handshake packet (packet ID 0x00, next state 1 = Status).
	var payload bytes.Buffer
	writeVarInt(&payload, 0x00)
	writeVarInt(&payload, mcProtocolVersion)
	writeMCString(&payload, addr)
	_ = binary.Write(&payload, binary.BigEndian, uint16(port))
	writeVarInt(&payload, 1)

	var frame bytes.Buffer
	writeVarInt(&frame, payload.Len())
	frame.Write(payload.Bytes())

	// 2. Status Request packet (length 1, packet ID 0x00).
	frame.WriteByte(0x01)
	frame.WriteByte(0x00)

	if _, err := conn.Write(frame.Bytes()); err != nil {
		return nil, fmt.Errorf("slp write request: %w", err)
	}

	br := bufio.NewReader(conn)
	pktLen, err := readVarInt(br)
	if err != nil {
		return nil, fmt.Errorf("slp read packet length: %w", err)
	}
	if pktLen <= 0 || pktLen > maxSLPPacketBytes {
		return nil, fmt.Errorf("slp invalid packet length %d", pktLen)
	}

	pktBuf := make([]byte, pktLen)
	if _, err := io.ReadFull(br, pktBuf); err != nil {
		return nil, fmt.Errorf("slp read packet body: %w", err)
	}

	pr := bytes.NewReader(pktBuf)
	pktID, err := readVarInt(pr)
	if err != nil {
		return nil, fmt.Errorf("slp read packet id: %w", err)
	}
	if pktID != 0x00 {
		return nil, fmt.Errorf("slp unexpected packet id 0x%02x", pktID)
	}

	jsonLen, err := readVarInt(pr)
	if err != nil {
		return nil, fmt.Errorf("slp read json length: %w", err)
	}
	if jsonLen < 0 || jsonLen > pr.Len() {
		return nil, fmt.Errorf("slp invalid json length %d", jsonLen)
	}
	jsonBytes := make([]byte, jsonLen)
	if _, err := io.ReadFull(pr, jsonBytes); err != nil {
		return nil, fmt.Errorf("slp read json body: %w", err)
	}

	var decoded struct {
		Version struct {
			Name     string `json:"name"`
			Protocol int    `json:"protocol"`
		} `json:"version"`
		Players struct {
			Max    int `json:"max"`
			Online int `json:"online"`
			Sample []struct {
				Name string `json:"name"`
				ID   string `json:"id"`
			} `json:"sample"`
		} `json:"players"`
		Description json.RawMessage `json:"description"`
	}
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		return nil, fmt.Errorf("slp decode status json: %w", err)
	}

	players := make([]core.PlayerInfo, 0, len(decoded.Players.Sample))
	for _, s := range decoded.Players.Sample {
		players = append(players, core.PlayerInfo{
			Name: s.Name,
			ID:   s.ID,
		})
	}

	return &core.PlayerStatus{
		Online:      decoded.Players.Online,
		Max:         decoded.Players.Max,
		Players:     players,
		ServerName:  parseMCDescription(decoded.Description),
		Version:     decoded.Version.Name,
		Source:      "slp",
		CollectedAt: time.Now().UTC(),
	}, nil
}

func (c *MinecraftClient) queryRCON(ctx context.Context, target core.QueryTarget, rconPortStr string) (*core.PlayerStatus, error) {
	portNum, err := strconv.Atoi(strings.TrimSpace(rconPortStr))
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, fmt.Errorf("invalid rcon_port %q", rconPortStr)
	}

	timeout := c.timeout()
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(portNum)))
	if err != nil {
		return nil, fmt.Errorf("rcon dial: %w", err)
	}
	defer conn.Close()

	if err := applyConnDeadline(ctx, conn, timeout); err != nil {
		return nil, err
	}

	password := target.Meta["rcon_password"]
	if password == "" {
		password = target.Password
	}

	const authReqID = int32(1)
	if err := writeRCONPacket(conn, authReqID, rconTypeAuth, password); err != nil {
		return nil, fmt.Errorf("rcon auth write: %w", err)
	}

	// Read packets until SERVERDATA_AUTH_RESPONSE (type 2), ignoring any
	// preceding empty SERVERDATA_RESPONSE_VALUE (type 0) sent by some servers.
	for {
		pkt, err := readRCONPacket(conn)
		if err != nil {
			return nil, fmt.Errorf("rcon auth read: %w", err)
		}
		if pkt.ID == -1 {
			return nil, errors.New("rcon authentication failed")
		}
		if pkt.Type == rconTypeAuthResponse {
			if pkt.ID != authReqID {
				return nil, errors.New("rcon authentication failed: mismatched id")
			}
			break
		}
	}

	const cmdReqID = int32(2)
	if err := writeRCONPacket(conn, cmdReqID, rconTypeExecCommand, "list"); err != nil {
		return nil, fmt.Errorf("rcon command write: %w", err)
	}

	resp, err := readRCONPacket(conn)
	if err != nil {
		return nil, fmt.Errorf("rcon command read: %w", err)
	}
	if resp.ID != cmdReqID {
		return nil, fmt.Errorf("rcon unexpected response id %d", resp.ID)
	}

	online, maxPlayers, players, err := parseMinecraftListOutput(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("rcon parse list: %w", err)
	}
	return &core.PlayerStatus{
		Online:      online,
		Max:         maxPlayers,
		Players:     players,
		Source:      "rcon",
		CollectedAt: time.Now().UTC(),
	}, nil
}

type rconPacket struct {
	ID   int32
	Type int32
	Body string
}

func writeRCONPacket(w io.Writer, id, typ int32, body string) error {
	bodyBytes := []byte(body)
	size := int32(4 + 4 + len(bodyBytes) + 2)
	buf := make([]byte, 4+size)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(size))
	binary.LittleEndian.PutUint32(buf[4:8], uint32(id))
	binary.LittleEndian.PutUint32(buf[8:12], uint32(typ))
	copy(buf[12:12+len(bodyBytes)], bodyBytes)
	// Last two bytes are already 0x00, 0x00.
	_, err := w.Write(buf)
	return err
}

func readRCONPacket(r io.Reader) (*rconPacket, error) {
	var size int32
	if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
		return nil, err
	}
	if size < 10 || size > maxRCONPacketBytes {
		return nil, fmt.Errorf("invalid rcon packet size %d", size)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	id := int32(binary.LittleEndian.Uint32(payload[0:4]))
	typ := int32(binary.LittleEndian.Uint32(payload[4:8]))
	body := string(bytes.TrimRight(payload[8:], "\x00"))
	return &rconPacket{
		ID:   id,
		Type: typ,
		Body: body,
	}, nil
}

var (
	reMCFormatCode = regexp.MustCompile(`§[0-9a-fk-orxA-FK-ORX]`)
	reMCListOfMax  = regexp.MustCompile(`(?i)There are\s+(\d+)\s+of a max(?:imum)? of\s+(\d+)\s+players online\s*:?\s*(.*)$`)
	reMCListSlash  = regexp.MustCompile(`(?i)There are\s+(\d+)\s*/\s*(\d+)\s+players online\s*:?\s*(.*)$`)
)

func parseMinecraftListOutput(out string) (online, maxPlayers int, players []core.PlayerInfo, err error) {
	trimmed := strings.TrimSpace(reMCFormatCode.ReplaceAllString(out, ""))
	var namesPart string
	matched := false
	if m := reMCListOfMax.FindStringSubmatch(trimmed); len(m) == 4 {
		online, _ = strconv.Atoi(m[1])
		maxPlayers, _ = strconv.Atoi(m[2])
		namesPart = m[3]
		matched = true
	} else if m := reMCListSlash.FindStringSubmatch(trimmed); len(m) == 4 {
		online, _ = strconv.Atoi(m[1])
		maxPlayers, _ = strconv.Atoi(m[2])
		namesPart = m[3]
		matched = true
	}
	if !matched {
		return 0, 0, nil, fmt.Errorf("unrecognized minecraft list output: %q", trimmed)
	}

	if namesPart = strings.TrimSpace(namesPart); namesPart != "" {
		for _, part := range strings.Split(namesPart, ",") {
			name := strings.TrimSpace(part)
			if name != "" {
				players = append(players, core.PlayerInfo{Name: name})
			}
		}
	}
	if online == 0 && len(players) > 0 {
		online = len(players)
	}
	return online, maxPlayers, players, nil
}

func parseMCDescription(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return strings.TrimSpace(str)
	}
	var obj struct {
		Text  string            `json:"text"`
		Extra []json.RawMessage `json:"extra"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		var b strings.Builder
		b.WriteString(obj.Text)
		for _, ex := range obj.Extra {
			b.WriteString(parseMCDescription(ex))
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}

func writeVarInt(buf *bytes.Buffer, v int) {
	uv := uint32(v)
	for {
		b := byte(uv & 0x7f)
		uv >>= 7
		if uv != 0 {
			b |= 0x80
		}
		buf.WriteByte(b)
		if uv == 0 {
			break
		}
	}
}

func writeMCString(buf *bytes.Buffer, s string) {
	writeVarInt(buf, len(s))
	buf.WriteString(s)
}

func readVarInt(r io.ByteReader) (int, error) {
	var result uint32
	var shift uint
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		result |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return int(int32(result)), nil
		}
		shift += 7
	}
	return 0, errors.New("varint exceeds 5 bytes")
}

func applyConnDeadline(ctx context.Context, conn net.Conn, fallback time.Duration) error {
	deadline := time.Now().Add(fallback)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	return conn.SetDeadline(deadline)
}
