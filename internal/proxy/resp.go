package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

// RESPValue represents any decoded RESP2 or RESP3 wire frame:
// +, -, :, $, *, _, #, ,, %, ~, >, !, =, (, |.
type RESPValue struct {
	Type     byte        `json:"type"`
	Str      string      `json:"str,omitempty"`
	Int      int64       `json:"int,omitempty"`
	Float    string      `json:"float,omitempty"`
	Bool     bool        `json:"bool,omitempty"`
	Null     bool        `json:"null,omitempty"`
	Verbatim string      `json:"verbatim_enc,omitempty"`
	Elems    []RESPValue `json:"elems,omitempty"`
	Pairs    []RESPPair  `json:"pairs,omitempty"`
	Attrs    []RESPPair  `json:"attrs,omitempty"`
	Raw      []byte      `json:"-"`
}

// RESPPair represents a key-value entry in a RESP3 Map (%) or Attribute (|) frame.
type RESPPair struct {
	Key   RESPValue `json:"key"`
	Value RESPValue `json:"value"`
}

type respPendingCmd struct {
	args          []string
	injectedError string
}

// ReadRESPValue reads one complete RESP2/3 value (including any leading '|' Attribute
// frames and inline commands) from r, returning the decoded value and its exact raw wire bytes.
func ReadRESPValue(r *bufio.Reader) (RESPValue, error) {
	return readRESPValueDepth(r, 0, false)
}

func readRESPPairs(r *bufio.Reader, depth, count int, rawBuf *bytes.Buffer) ([]RESPPair, error) {
	pairs := make([]RESPPair, 0, count)
	for i := 0; i < count; i++ {
		k, err := readRESPValueDepth(r, depth+1, false)
		if err != nil {
			return nil, err
		}
		rawBuf.Write(k.Raw)
		v, err := readRESPValueDepth(r, depth+1, false)
		if err != nil {
			return nil, err
		}
		rawBuf.Write(v.Raw)
		pairs = append(pairs, RESPPair{Key: k, Value: v})
	}
	return pairs, nil
}

func readRESPValueDepth(r *bufio.Reader, depth int, allowInline bool) (RESPValue, error) {
	if depth > 64 {
		return RESPValue{}, errors.New("resp: nesting depth exceeded")
	}
	var attrs []RESPPair
	var rawBuf bytes.Buffer
	finish := func(v RESPValue) (RESPValue, error) {
		v.Raw = append([]byte(nil), rawBuf.Bytes()...)
		if len(attrs) > 0 {
			v.Attrs = attrs
		}
		return v, nil
	}

	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return RESPValue{}, err
		}
		if len(line) == 0 {
			continue
		}
		rawBuf.Write(line)
		trimmed := trimCRLF(line)
		if len(trimmed) == 0 {
			if allowInline {
				continue
			}
			return RESPValue{}, errors.New("resp: empty frame")
		}

		prefix := trimmed[0]
		body := string(trimmed[1:])

		switch prefix {
		case '+', '-', '(':
			return finish(RESPValue{Type: prefix, Str: body})
		case ':':
			n, perr := strconv.ParseInt(body, 10, 64)
			if perr != nil {
				return RESPValue{}, fmt.Errorf("resp: invalid integer %q: %w", body, perr)
			}
			return finish(RESPValue{Type: prefix, Int: n})
		case ',':
			return finish(RESPValue{Type: prefix, Float: body})
		case '_':
			return finish(RESPValue{Type: '_', Null: true})
		case '#':
			if body != "t" && body != "f" {
				return RESPValue{}, fmt.Errorf("resp: invalid bool %q", body)
			}
			return finish(RESPValue{Type: '#', Bool: body == "t"})

		case '$', '!', '=':
			if prefix == '$' && body == "?" {
				// RESP3 streamed bulk string: ;<len>\r\n<bytes>\r\n...;0\r\n
				var assembled bytes.Buffer
				for {
					hdrLine, herr := r.ReadBytes('\n')
					if herr != nil {
						return RESPValue{}, herr
					}
					rawBuf.Write(hdrLine)
					ht := trimCRLF(hdrLine)
					if len(ht) < 2 || ht[0] != ';' {
						return RESPValue{}, fmt.Errorf("resp: invalid streamed chunk header %q", string(ht))
					}
					clen, cerr := strconv.Atoi(string(ht[1:]))
					if cerr != nil || clen < 0 {
						return RESPValue{}, fmt.Errorf("resp: invalid streamed chunk len %q", string(ht[1:]))
					}
					if clen == 0 {
						break
					}
					chunk := make([]byte, clen+2)
					if _, cerr := io.ReadFull(r, chunk); cerr != nil {
						return RESPValue{}, cerr
					}
					rawBuf.Write(chunk)
					assembled.Write(chunk[:clen])
				}
				return finish(RESPValue{Type: '$', Str: assembled.String()})
			}

			n, perr := strconv.Atoi(body)
			if perr != nil {
				return RESPValue{}, fmt.Errorf("resp: invalid bulk length %q: %w", body, perr)
			}
			if n < 0 {
				return finish(RESPValue{Type: prefix, Null: true})
			}
			buf := make([]byte, n+2)
			if _, rerr := io.ReadFull(r, buf); rerr != nil {
				return RESPValue{}, rerr
			}
			rawBuf.Write(buf)
			data := buf[:n]
			val := RESPValue{Type: prefix}
			if prefix == '=' && len(data) >= 4 && data[3] == ':' {
				val.Verbatim = string(data[:3])
				val.Str = string(data[4:])
			} else {
				val.Str = string(data)
			}
			return finish(val)

		case '*', '~', '>':
			if body == "?" {
				// RESP3 streamed aggregate terminated by ".\r\n"
				var elems []RESPValue
				for {
					peek, perr := r.Peek(1)
					if perr != nil {
						return RESPValue{}, perr
					}
					if peek[0] == '.' {
						endLine, eerr := r.ReadBytes('\n')
						if eerr != nil {
							return RESPValue{}, eerr
						}
						rawBuf.Write(endLine)
						break
					}
					elem, eerr := readRESPValueDepth(r, depth+1, false)
					if eerr != nil {
						return RESPValue{}, eerr
					}
					rawBuf.Write(elem.Raw)
					elems = append(elems, elem)
				}
				return finish(RESPValue{Type: prefix, Elems: elems})
			}

			count, perr := strconv.Atoi(body)
			if perr != nil {
				return RESPValue{}, fmt.Errorf("resp: invalid array count %q: %w", body, perr)
			}
			if count < 0 {
				return finish(RESPValue{Type: prefix, Null: true})
			}
			elems := make([]RESPValue, 0, count)
			for i := 0; i < count; i++ {
				elem, eerr := readRESPValueDepth(r, depth+1, false)
				if eerr != nil {
					return RESPValue{}, eerr
				}
				rawBuf.Write(elem.Raw)
				elems = append(elems, elem)
			}
			return finish(RESPValue{Type: prefix, Elems: elems})

		case '%':
			count, perr := strconv.Atoi(body)
			if perr != nil {
				return RESPValue{}, fmt.Errorf("resp: invalid map count %q: %w", body, perr)
			}
			if count < 0 {
				return finish(RESPValue{Type: '%', Null: true})
			}
			pairs, perr := readRESPPairs(r, depth, count, &rawBuf)
			if perr != nil {
				return RESPValue{}, perr
			}
			return finish(RESPValue{Type: '%', Pairs: pairs})

		case '|':
			count, perr := strconv.Atoi(body)
			if perr != nil || count < 0 {
				return RESPValue{}, fmt.Errorf("resp: invalid attribute count %q", body)
			}
			pairs, perr := readRESPPairs(r, depth, count, &rawBuf)
			if perr != nil {
				return RESPValue{}, perr
			}
			attrs = append(attrs, pairs...)
			// Attribute frame precedes the actual reply value; continue loop to read it.
			continue

		default:
			if !allowInline {
				return RESPValue{}, fmt.Errorf("resp: unknown type prefix %q", prefix)
			}
			fields := strings.Fields(string(trimmed))
			elems := make([]RESPValue, len(fields))
			for i, f := range fields {
				elems[i] = RESPValue{Type: '$', Str: f}
			}
			return RESPValue{
				Type:  '*',
				Elems: elems,
				Raw:   append([]byte(nil), rawBuf.Bytes()...),
			}, nil
		}
	}
}

func trimCRLF(b []byte) []byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	return bytes.TrimSuffix(b, []byte("\r"))
}

func (v RESPValue) commandArgs() []string {
	if v.Type != '*' || len(v.Elems) == 0 {
		return nil
	}
	args := make([]string, len(v.Elems))
	for i, e := range v.Elems {
		args[i] = e.Str
	}
	return args
}

func (p *Proxy) handleRedisConn(client net.Conn) {
	defer client.Close()

	upstream, err := net.DialTimeout(p.redisTargetNet, p.redisTarget, 10*time.Second)
	if err != nil {
		_, _ = client.Write([]byte("-ERR kavach proxy: upstream redis connect failed: " + err.Error() + "\r\n"))
		return
	}
	defer upstream.Close()
	p.trackConn(upstream)
	defer p.untrackConn(upstream)

	clientBR := bufio.NewReaderSize(client, 32*1024)
	upBR := bufio.NewReaderSize(upstream, 32*1024)

	pendingCh := make(chan respPendingCmd, 256)
	var wg sync.WaitGroup
	wg.Add(1)

	// Writer goroutine: Upstream replies + injected errors -> Client + Kavach step emission.
	go func() {
		defer wg.Done()
		for pending := range pendingCh {
			cmdName := ""
			if len(pending.args) > 0 {
				cmdName = strings.ToUpper(pending.args[0])
			}
			if pending.injectedError != "" {
				wireErr := formatRedisInjectedError(pending.injectedError)
				if _, werr := client.Write([]byte(wireErr)); werr != nil {
					return
				}
				errMsg := strings.TrimPrefix(strings.TrimSuffix(wireErr, "\r\n"), "-")
				p.recordRedisStep(pending.args, RESPValue{Type: '-', Str: errMsg}, errMsg, true)
				continue
			}

			for {
				reply, rerr := ReadRESPValue(upBR)
				if rerr != nil {
					return
				}
				if _, werr := client.Write(reply.Raw); werr != nil {
					return
				}
				// RESP3 out-of-band push frame while waiting on non-pubsub command reply.
				if reply.Type == '>' && cmdName != "SUBSCRIBE" && cmdName != "PSUBSCRIBE" && cmdName != "SSUBSCRIBE" {
					p.recordRedisPush(reply)
					continue
				}
				errStr := ""
				if reply.Type == '-' || reply.Type == '!' {
					errStr = reply.Str
				}
				p.recordRedisStep(pending.args, reply, errStr, false)
				break
			}
		}
	}()

	// Reader loop: Client RESP2/3 commands -> Upstream.
	for {
		val, err := readRESPValueDepth(clientBR, 0, true)
		if err != nil {
			break
		}
		args := val.commandArgs()
		cmdName := ""
		if len(args) > 0 {
			cmdName = strings.ToUpper(args[0])
		}

		errCode, drop := p.faults.NextRedis(cmdName)
		if drop {
			p.recordPGDropMarker("redis", strings.Join(args, " "))
			_ = client.Close()
			_ = upstream.Close()
			break
		}
		if errCode != "" {
			pendingCh <- respPendingCmd{args: args, injectedError: errCode}
			continue
		}

		if _, werr := upstream.Write(val.Raw); werr != nil {
			break
		}
		pendingCh <- respPendingCmd{args: args}
		if cmdName == "QUIT" {
			break
		}
	}

	close(pendingCh)
	wg.Wait()
}

func formatRedisInjectedError(code string) string {
	switch strings.ToUpper(code) {
	case "LOADING":
		return "-LOADING Redis is loading the dataset in memory\r\n"
	case "READONLY":
		return "-READONLY You can't write against a read only replica.\r\n"
	default:
		return "-ERR " + code + "\r\n"
	}
}

func (p *Proxy) recordRedisStep(args []string, reply RESPValue, errStr string, injectedFault bool) {
	if len(args) == 0 {
		return
	}
	seq := p.redisCommands.Add(1)
	cmdUpper := strings.ToUpper(args[0])
	cmdLower := strings.ToLower(args[0])
	keyArgs := extractRedisKeyArgs(cmdLower, args)

	reqBytes := marshalGatewayRequest("redis", cmdUpper, cmdUpper, keyArgs, args[1:], nil)

	respBytes, _ := json.Marshal(reply)

	inputRec := journal.Record{
		Type:     journal.TypeInput,
		Source:   "redis:" + cmdLower,
		Position: strconv.FormatInt(seq, 10),
		Data:     reqBytes,
	}

	interior := []journal.Record{
		{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  "redis:" + cmdLower,
			Request:  reqBytes,
			Response: respBytes,
			Error:    errStr,
			Scope:    journal.ScopeRemote,
		},
	}

	if isMutatingRedisCommand(cmdUpper) && errStr == "" {
		interior = append(interior, journal.Record{
			Type:  journal.TypeOutput,
			Sink:  "redis:" + cmdLower,
			Data:  respBytes,
			Scope: journal.ScopeRemote,
		})
	}
	if errStr != "" || injectedFault {
		interior = append(interior, journal.Record{
			Type:    journal.TypeMarker,
			Flags:   journal.FlagCritical,
			Kind:    journal.MarkerError,
			Message: errStr,
		})
	}

	_ = p.emitter.EmitStep(time.Now().UTC().UnixNano(), inputRec, interior...)
}

func (p *Proxy) recordRedisPush(push RESPValue) {
	b, _ := json.Marshal(push)
	_ = p.emitter.EmitStep(
		time.Now().UTC().UnixNano(),
		journal.Record{
			Type:   journal.TypeInput,
			Source: "redis:push",
			Data:   b,
		},
		journal.Record{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  "redis:push",
			Response: b,
			Scope:    journal.ScopeRemote,
		},
	)
}

func extractRedisKeyArgs(cmdLower string, args []string) []string {
	if len(args) <= 1 {
		return nil
	}
	switch cmdLower {
	case "mget":
		return append([]string(nil), args[1:]...)
	case "mset", "msetnx":
		var out []string
		for i := 1; i < len(args); i += 2 {
			out = append(out, args[i])
		}
		return out
	case "eval", "evalsha":
		if len(args) >= 4 {
			if n, err := strconv.Atoi(args[2]); err == nil && n > 0 && 3+n <= len(args) {
				return append([]string(nil), args[3:3+n]...)
			}
		}
		return []string{args[1]}
	default:
		return []string{args[1]}
	}
}

func isMutatingRedisCommand(cmdUpper string) bool {
	switch cmdUpper {
	case "SET", "SETEX", "PSETEX", "SETNX", "MSET", "MSETNX", "GETSET", "GETDEL",
		"DEL", "UNLINK", "INCR", "DECR", "INCRBY", "DECRBY", "INCRBYFLOAT", "APPEND",
		"HSET", "HSETNX", "HMSET", "HDEL", "HINCRBY", "HINCRBYFLOAT",
		"LPUSH", "RPUSH", "LPOP", "RPOP", "LSET", "LTRIM", "LREM",
		"SADD", "SREM", "SPOP", "ZADD", "ZREM", "ZINCRBY",
		"EXPIRE", "PEXPIRE", "EXPIREAT", "PERSIST", "RENAME", "RENAMENX",
		"FLUSHDB", "FLUSHALL", "EVAL", "EVALSHA", "PUBLISH", "XADD":
		return true
	default:
		return false
	}
}
