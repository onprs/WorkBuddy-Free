package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/onprs/workbuddy-free/internal/credential"
)

var (
	ErrProxyInUse   = errors.New("代理正在被账号或全局设置使用")
	ErrProxyMissing = errors.New("代理不存在")
)

type Proxy struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

func (p Proxy) Public() Proxy {
	parsed, err := url.Parse(p.URL)
	if err != nil || parsed.Host == "" {
		p.URL = ""
		return p
	}
	p.URL = parsed.Scheme + "://" + parsed.Host
	if parsed.User != nil {
		p.URL = parsed.Scheme + "://***@" + parsed.Host
	}
	return p
}

func (s *Store) loadProxySnapshot(ctx context.Context) (*proxySnapshot, error) {
	if snap := s.proxyCache.Load(); snap != nil {
		return snap, nil
	}
	s.proxyLoadMu.Lock()
	defer s.proxyLoadMu.Unlock()
	if snap := s.proxyCache.Load(); snap != nil {
		return snap, nil
	}
	s.cacheMu.Lock()
	gen := s.proxyGen
	s.cacheMu.Unlock()

	rows, err := s.db.QueryContext(ctx, `SELECT id,name,sealed_url FROM outbound_proxies ORDER BY name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := make([]Proxy, 0)
	byID := make(map[string]Proxy)
	for rows.Next() {
		p, err := s.scanProxy(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, p)
		byID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	snap := &proxySnapshot{list: list, byID: byID}
	s.proxyLoads.Add(1)
	s.cacheMu.Lock()
	if s.proxyGen == gen {
		s.proxyCache.Store(snap)
	}
	s.cacheMu.Unlock()
	return snap, nil
}

func (s *Store) ListProxies(ctx context.Context) ([]Proxy, error) {
	snap, err := s.loadProxySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]Proxy, len(snap.list))
	for i, p := range snap.list {
		items[i] = p.Public()
	}
	return items, nil
}

func (s *Store) GetProxy(ctx context.Context, id string) (Proxy, error) {
	snap, err := s.loadProxySnapshot(ctx)
	if err != nil {
		return Proxy{}, err
	}
	p, ok := snap.byID[id]
	if !ok {
		return Proxy{}, sql.ErrNoRows
	}
	return p, nil
}

func (s *Store) scanProxy(row interface{ Scan(...any) error }) (Proxy, error) {
	var p Proxy
	var sealed []byte
	if err := row.Scan(&p.ID, &p.Name, &sealed); err != nil {
		return Proxy{}, err
	}
	plain, err := credential.Open(s.key, sealed)
	if err != nil {
		return Proxy{}, fmt.Errorf("解密代理配置: %w", err)
	}
	p.URL = string(plain)
	return p, nil
}

// SaveProxy 用空指针区分“保持原地址”和实际替换敏感地址。
func (s *Store) SaveProxy(ctx context.Context, id string, name, address *string) (Proxy, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Proxy{}, err
	}
	defer tx.Rollback()
	item := Proxy{ID: id}
	creating := id == ""
	if creating {
		var raw [12]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return Proxy{}, err
		}
		item.ID = "px_" + hex.EncodeToString(raw[:])
	} else {
		item, err = s.scanProxy(tx.QueryRowContext(ctx, `SELECT id,name,sealed_url FROM outbound_proxies WHERE id=?`, id))
		if err != nil {
			return Proxy{}, err
		}
	}
	if name != nil {
		item.Name = strings.TrimSpace(*name)
	}
	if address != nil {
		item.URL = strings.TrimSpace(*address)
	}
	if item.Name == "" || len(item.Name) > 80 || item.URL == "" {
		return Proxy{}, errors.New("代理名称或地址无效")
	}
	sealed, err := credential.Seal(s.key, []byte(item.URL))
	if err != nil {
		return Proxy{}, err
	}
	if creating {
		_, err = tx.ExecContext(ctx, `INSERT INTO outbound_proxies(id,name,sealed_url) VALUES(?,?,?)`, item.ID, item.Name, sealed)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE outbound_proxies SET name=?,sealed_url=? WHERE id=?`, item.Name, sealed, item.ID)
	}
	if err != nil {
		return Proxy{}, err
	}
	if err := tx.Commit(); err != nil {
		return Proxy{}, err
	}
	s.invalidateProxies()
	return item.Public(), nil
}

func (s *Store) DeleteProxy(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	settings, err := readSettings(ctx, tx)
	if err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM accounts WHERE proxy_id=?`, id).Scan(&count); err != nil {
		return err
	}
	if count > 0 || settings.GlobalProxyID == id {
		return ErrProxyInUse
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM outbound_proxies WHERE id=?`, id)
	if err != nil {
		return err
	}
	count64, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count64 == 0 {
		return sql.ErrNoRows
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateProxies()
	return nil
}

func requireProxy(ctx context.Context, tx *sql.Tx, id string) error {
	if id == "" || id == "direct" {
		return nil
	}
	var found string
	err := tx.QueryRowContext(ctx, `SELECT id FROM outbound_proxies WHERE id=?`, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrProxyMissing
	}
	return err
}
