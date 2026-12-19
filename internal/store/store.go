// Package store menyimpan link, sesi, dan port tetap project di SQLite.
// Hanya hash token dan hash sesi yang disimpan, tidak pernah nilai mentahnya.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite" // driver pure Go, nama driver "sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrNotFound dikembalikan bila data tidak ada atau tidak lagi berlaku
// (hash salah, port salah, dicabut, kedaluwarsa, atau sudah terpakai).
var ErrNotFound = errors.New("store: tidak ditemukan")

// ErrPortTaken dikembalikan SetPort bila port sudah dipegang project lain.
var ErrPortTaken = errors.New("store: port sudah dipegang project lain")

// maxSessionsPerLink batas sesi per link; yang tertua dibuang bila lebih.
const maxSessionsPerLink = 20

// Link adalah satu tautan akses ke sebuah port dev. Kind: "share" atau "owner".
type Link struct {
	ID                   int64
	Port                 int
	Project, Label, Kind string
	// ProjectName: nama folder project runner yang menjadi konteks link saat dibuat; kosong bila tak diketahui
	// (link buatan manual, atau link lama sebelum kolom ini ada).
	ProjectName                          string
	CreatedAt, ExpiresAt, TokenExpiresAt time.Time
	TokenUsedAt, RevokedAt               *time.Time
}

// Store membungkus koneksi SQLite.
type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS links (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	port             INTEGER NOT NULL,
	project          TEXT    NOT NULL,
	project_name     TEXT    NOT NULL DEFAULT '',
	label            TEXT    NOT NULL DEFAULT '',
	token_hash       TEXT    NOT NULL UNIQUE,
	kind             TEXT    NOT NULL CHECK (kind IN ('share','owner')),
	created_at       INTEGER NOT NULL,
	expires_at       INTEGER NOT NULL,
	token_expires_at INTEGER NOT NULL,
	token_used_at    INTEGER,
	revoked_at       INTEGER
);
CREATE INDEX IF NOT EXISTS links_port ON links(port);
CREATE TABLE IF NOT EXISTS sessions (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	link_id      INTEGER NOT NULL REFERENCES links(id) ON DELETE CASCADE,
	session_hash TEXT    NOT NULL UNIQUE,
	expires_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS project_ports (
	project TEXT    NOT NULL UNIQUE,
	port    INTEGER NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS project_listen_history (
	project TEXT    NOT NULL,
	port    INTEGER NOT NULL,
	seen    INTEGER NOT NULL, -- urutan per project (makin besar makin baru)
	PRIMARY KEY (project, port)
);
CREATE TABLE IF NOT EXISTS custom_commands (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	project    TEXT    NOT NULL,
	name       TEXT    NOT NULL,
	command    TEXT    NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS custom_commands_project ON custom_commands(project);
CREATE TABLE IF NOT EXISTS totp_state (
	id        INTEGER PRIMARY KEY CHECK (id = 1),
	last_step INTEGER NOT NULL
);`

// Open membuka (dan membuat skema bila belum ada) database di path.
// ":memory:" didukung untuk tes.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// Satu koneksi saja: menghindari "database is locked" dan membuat
	// ":memory:" konsisten (tiap koneksi baru akan punya database kosong sendiri).
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA busy_timeout = 5000`,
		`PRAGMA foreign_keys = ON`,
		schema,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: siapkan database: %w", err)
		}
	}
	if err := migrateLinkProjectName(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrasi nama project link: %w", err)
	}
	if err := migrateListenPorts(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrasi port listen: %w", err)
	}
	return &Store{db: db}, nil
}

// migrateListenPorts memindahkan tabel lama project_listen_ports (satu port per project) ke
// project_listen_history (beberapa port per project), lalu membuang tabel lama. Idempoten:
// tanpa tabel lama tidak melakukan apa-apa; gagal di tengah jalan membatalkan seluruh transaksi.
// Dua proses yang membuka database lama bersamaan: yang kalah balapan gagal ("no such table") karena yang menang
// sudah membuang tabelnya; itu sukses (lihat listenPortsRaceOK).
func migrateListenPorts(db *sql.DB) error {
	if has, err := hasListenPortsTable(db); err != nil || !has {
		return err
	}
	return listenPortsRaceOK(db, moveListenPorts(db))
}

func hasListenPortsTable(db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'project_listen_ports'`).Scan(&n)
	return n > 0, err
}

// listenPortsRaceOK: galat migrasi (err) tidak dianggap gagal bila tabel lama sudah tidak ada (proses lain sudah
// menyelesaikannya); galat lain, atau galat saat memeriksa ulang, dikembalikan.
func listenPortsRaceOK(db *sql.DB, err error) error {
	if err == nil {
		return nil
	}
	if has, cerr := hasListenPortsTable(db); cerr == nil && !has {
		return nil
	}
	return err
}

func moveListenPorts(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO project_listen_history (project, port, seen)
		SELECT project, port, 1 FROM project_listen_ports`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE project_listen_ports`); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateLinkProjectName menambah kolom links.project_name pada database lama (skema lama tidak punya). Link lama
// mendapat nama kosong. Idempoten.
func migrateLinkProjectName(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('links') WHERE name = 'project_name'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	return addLinkProjectName(db)
}

// addLinkProjectName menjalankan ALTER-nya. "duplicate column name" = sukses: proses lain yang membuka database yang
// sama bersamaan sudah menambahkannya di antara pemeriksaan dan ALTER (hasil akhirnya sama).
func addLinkProjectName(db *sql.DB) error {
	_, err := db.Exec(`ALTER TABLE links ADD COLUMN project_name TEXT NOT NULL DEFAULT ''`)
	if err != nil && strings.Contains(err.Error(), "duplicate column name") {
		return nil
	}
	return err
}

// Close menutup database.
func (s *Store) Close() error { return s.db.Close() }

func unix(t time.Time) int64 { return t.UTC().Unix() }

func fromUnix(v int64) time.Time { return time.Unix(v, 0).UTC() }

func fromNull(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromUnix(v.Int64)
	return &t
}

const linkCols = `l.id, l.port, l.project, l.project_name, l.label, l.kind, l.created_at, l.expires_at,
	l.token_expires_at, l.token_used_at, l.revoked_at`

type scanner interface{ Scan(dest ...any) error }

func scanLink(r scanner) (Link, error) {
	var l Link
	var created, expires, tokExp int64
	var used, revoked sql.NullInt64
	if err := r.Scan(&l.ID, &l.Port, &l.Project, &l.ProjectName, &l.Label, &l.Kind,
		&created, &expires, &tokExp, &used, &revoked); err != nil {
		return Link{}, err
	}
	l.CreatedAt, l.ExpiresAt, l.TokenExpiresAt = fromUnix(created), fromUnix(expires), fromUnix(tokExp)
	l.TokenUsedAt, l.RevokedAt = fromNull(used), fromNull(revoked)
	return l, nil
}

// InsertLink menyimpan link baru beserta hash tokennya dan mengembalikan ID-nya.
func (s *Store) InsertLink(ctx context.Context, l Link, tokenHash string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO links (port, project, project_name, label, token_hash, kind, created_at, expires_at, token_expires_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		l.Port, l.Project, l.ProjectName, l.Label, tokenHash, l.Kind,
		unix(l.CreatedAt), unix(l.ExpiresAt), unix(l.TokenExpiresAt))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// RedeemToken menukar token: hash cocok, port sama, belum dicabut, dan
// now < TokenExpiresAt serta now < ExpiresAt. Token link "owner" sekali pakai:
// ditandai lewat satu UPDATE ... WHERE token_used_at IS NULL, jadi dua penukaran
// paralel hanya satu yang berhasil. Token "share" boleh dipakai berkali-kali
// sampai kedaluwarsa. Sifat ini mengikuti kind di database, bukan pilihan pemanggil.
// Selain itu ErrNotFound.
func (s *Store) RedeemToken(ctx context.Context, tokenHash string, port int, now time.Time) (Link, error) {
	const cond = `token_hash = ? AND port = ? AND revoked_at IS NULL
		AND ? < token_expires_at AND ? < expires_at`
	n := unix(now)
	res, err := s.db.ExecContext(ctx,
		`UPDATE links SET token_used_at = ? WHERE kind = 'owner' AND token_used_at IS NULL AND `+cond,
		n, tokenHash, port, n, n)
	if err != nil {
		return Link{}, err
	}
	c, err := res.RowsAffected()
	if err != nil {
		return Link{}, err
	}
	// Owner yang baru ditandai terpakai: baca barisnya. Selain itu hanya share yang boleh lolos
	// (owner yang sudah terpakai tidak cocok kind = 'share').
	kindCond := ` AND kind = 'share'`
	if c == 1 {
		kindCond = ` AND kind = 'owner'`
	}
	// token_hash unik, jadi pembacaan ini pasti baris yang sama dengan UPDATE di atas.
	q := `SELECT ` + linkCols + ` FROM links l WHERE ` + cond + kindCond
	l, err := scanLink(s.db.QueryRowContext(ctx, q, tokenHash, port, n, n))
	if errors.Is(err, sql.ErrNoRows) {
		return Link{}, ErrNotFound
	}
	return l, err
}

// InsertSession menyimpan sesi (hanya hash-nya) milik sebuah link. Tiap link paling banyak
// maxSessionsPerLink sesi; yang tertua dibuang (satu transaksi dengan penyisipan).
func (s *Store) InsertSession(ctx context.Context, linkID int64, sessionHash string, expires time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (link_id, session_hash, expires_at) VALUES (?,?,?)`,
		linkID, sessionHash, unix(expires)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM sessions WHERE link_id = ? AND id NOT IN
		 (SELECT id FROM sessions WHERE link_id = ? ORDER BY id DESC LIMIT ?)`,
		linkID, linkID, maxSessionsPerLink); err != nil {
		return err
	}
	return tx.Commit()
}

// PurgeExpired menghapus sesi yang kedaluwarsa atau milik link yang dicabut/kedaluwarsa, lalu
// link yang sudah kedaluwarsa lebih dari 1 hari. Mengembalikan jumlah baris yang terhapus.
func (s *Store) PurgeExpired(ctx context.Context, now time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := unix(now)
	var total int64
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM sessions WHERE expires_at <= ? OR link_id IN
		  (SELECT id FROM links WHERE revoked_at IS NOT NULL OR expires_at <= ?)`, []any{n, n}},
		{`DELETE FROM links WHERE expires_at < ?`, []any{n - 24*60*60}},
	} {
		res, err := tx.ExecContext(ctx, q.sql, q.args...)
		if err != nil {
			return 0, err
		}
		c, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += c
	}
	return total, tx.Commit()
}

// LastTOTPStep mengembalikan langkah TOTP terakhir yang diterima, atau -1 bila belum pernah.
func (s *Store) LastTOTPStep(ctx context.Context) (int64, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT last_step FROM totp_state WHERE id = 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	return v, err
}

// SetLastTOTPStep menyimpan langkah TOTP terakhir yang diterima (tabel satu baris).
func (s *Store) SetLastTOTPStep(ctx context.Context, step int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO totp_state (id, last_step) VALUES (1, ?)
		 ON CONFLICT(id) DO UPDATE SET last_step = excluded.last_step`, step)
	return err
}

// LinkBySession mengembalikan link pemilik sesi. ErrNotFound bila sesi
// kedaluwarsa, link dicabut, atau link kedaluwarsa.
func (s *Store) LinkBySession(ctx context.Context, sessionHash string, now time.Time) (Link, error) {
	n := unix(now)
	l, err := scanLink(s.db.QueryRowContext(ctx,
		`SELECT `+linkCols+` FROM sessions s JOIN links l ON l.id = s.link_id
		 WHERE s.session_hash = ? AND s.expires_at > ? AND l.revoked_at IS NULL AND l.expires_at > ?`,
		sessionHash, n, n))
	if errors.Is(err, sql.ErrNoRows) {
		return Link{}, ErrNotFound
	}
	return l, err
}

// Revoke mencabut satu link. Mencabut link yang sudah dicabut tidak mengubah apa pun.
func (s *Store) Revoke(ctx context.Context, linkID int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE links SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, unix(now), linkID)
	return err
}

// RevokeByPort mencabut semua link (share dan owner) untuk satu port dan mengembalikan jumlah yang baru dicabut.
func (s *Store) RevokeByPort(ctx context.Context, port int, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE links SET revoked_at = ? WHERE port = ? AND revoked_at IS NULL`, unix(now), port)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RevokeByPortAndProject mencabut link (share dan owner) pada satu port yang milik project tertentu: kolom
// `project` (cwd penuh) adalah dir atau di bawah dir (proses dev bisa ber-cwd di subfolder, mis. dir/web), ATAU
// kolom `project_name` sama dengan name (menutup kasus cwd di luar folder project). Link project lain di port yang
// sama tidak tersentuh. dir dan name kosong tidak pernah mencocokkan apa pun. Mengembalikan jumlah yang baru dicabut.
func (s *Store) RevokeByPortAndProject(ctx context.Context, port int, dir, name string, now time.Time) (int64, error) {
	dir = strings.TrimRight(dir, "/")
	if dir == "" && name == "" {
		return 0, nil // jangan pernah mencocokkan semua project
	}
	// Bagian yang kosong diganti kondisi palsu supaya tidak mencocokkan "" ke baris mana pun.
	cond, args := []string{}, []any{unix(now), port}
	if dir != "" {
		cond = append(cond, `project = ? OR substr(project, 1, length(?)) = ?`)
		args = append(args, dir, dir+"/", dir+"/")
	}
	if name != "" {
		cond = append(cond, `(project_name <> '' AND project_name = ?)`)
		args = append(args, name)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE links SET revoked_at = ? WHERE port = ? AND revoked_at IS NULL AND (`+strings.Join(cond, " OR ")+`)`, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ActiveSessions menghitung sesi yang kini masih berlaku (belum kedaluwarsa, link belum dicabut/kedaluwarsa).
func (s *Store) ActiveSessions(ctx context.Context, now time.Time) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions s JOIN links l ON l.id = s.link_id
		 WHERE s.expires_at > ? AND l.revoked_at IS NULL AND l.expires_at > ?`, unix(now), unix(now)).Scan(&n)
	return n, err
}

// RevokeAllLinks mencabut semua link (share dan owner) di semua port; sesi turunannya ikut tak valid
// (LinkBySession mensyaratkan link belum dicabut). Mengembalikan jumlah link yang baru dicabut.
func (s *Store) RevokeAllLinks(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE links SET revoked_at = ? WHERE revoked_at IS NULL`, unix(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListActiveShare mendaftar link share yang belum dicabut dan belum kedaluwarsa, terbaru dulu.
func (s *Store) ListActiveShare(ctx context.Context, now time.Time) ([]Link, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+linkCols+` FROM links l
		 WHERE l.kind = 'share' AND l.revoked_at IS NULL AND l.expires_at > ?
		 ORDER BY l.created_at DESC, l.id DESC`, unix(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// PortFor mengembalikan port tetap sebuah project, bila sudah ada.
func (s *Store) PortFor(ctx context.Context, project string) (port int, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT port FROM project_ports WHERE project = ?`, project).Scan(&port)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return port, true, nil
}

// SetPort menyimpan port tetap project. ErrPortTaken bila port sudah dipegang project lain;
// galat database lain dikembalikan apa adanya.
func (s *Store) SetPort(ctx context.Context, project string, port int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO project_ports (project, port) VALUES (?, ?)
		 ON CONFLICT(project) DO UPDATE SET port = excluded.port`, project, port)
	var se *sqlite.Error
	// Konflik project sudah ditangani ON CONFLICT, jadi UNIQUE yang tersisa hanya kolom port.
	if errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return ErrPortTaken
	}
	return err
}

// MaxListenPorts batas port listen yang diingat per project; yang paling lama dilihat dibuang lebih dulu.
const MaxListenPorts = 8

// ListenPorts mengembalikan port listen sah yang pernah tercatat untuk project (bisa berbeda dari port
// tetap bila app mengabaikan env PORT), paling baru dilihat dulu. Kosong bila belum ada.
func (s *Store) ListenPorts(ctx context.Context, project string) ([]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT port FROM project_listen_history WHERE project = ? ORDER BY seen DESC`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AddListenPort mencatat port listen sah milik project sebagai yang terbaru, dan membuang yang paling
// lama bila lebih dari MaxListenPorts. Tidak unik antar project: dua project boleh pernah memakai port yang sama.
func (s *Store) AddListenPort(ctx context.Context, project string, port int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO project_listen_history (project, port, seen)
		 VALUES (?, ?, (SELECT COALESCE(MAX(seen), 0) + 1 FROM project_listen_history WHERE project = ?))
		 ON CONFLICT(project, port) DO UPDATE SET seen = excluded.seen`, project, port, project); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_listen_history WHERE project = ? AND port NOT IN
		 (SELECT port FROM project_listen_history WHERE project = ? ORDER BY seen DESC LIMIT ?)`,
		project, project, MaxListenPorts); err != nil {
		return err
	}
	return tx.Commit()
}

// TokenKnown: hash token ada di tabel links, apa pun statusnya (dicabut, kedaluwarsa, terpakai).
// Dipakai untuk membedakan token Gate dari parameter `t` milik app dev; tidak membocorkan status.
func (s *Store) TokenKnown(ctx context.Context, tokenHash string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM links WHERE token_hash = ?`, tokenHash).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// CustomCommand adalah perintah shell buatan pemilik untuk satu project (nama folder).
type CustomCommand struct {
	ID                     int64
	Project, Name, Command string
}

// AddCustom menyimpan custom command baru dan mengembalikan ID-nya.
func (s *Store) AddCustom(ctx context.Context, project, name, command string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO custom_commands (project, name, command, created_at) VALUES (?, ?, ?, ?)`,
		project, name, command, unix(time.Now()))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateCustom mengubah nama dan perintah. ErrNotFound bila id tidak ada.
func (s *Store) UpdateCustom(ctx context.Context, id int64, name, command string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE custom_commands SET name = ?, command = ? WHERE id = ?`, name, command, id)
	return affectedOrNotFound(res, err)
}

// DeleteCustom menghapus satu custom command. ErrNotFound bila id tidak ada.
func (s *Store) DeleteCustom(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM custom_commands WHERE id = ?`, id)
	return affectedOrNotFound(res, err)
}

func affectedOrNotFound(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListCustom mendaftar custom command satu project, urut pembuatan.
func (s *Store) ListCustom(ctx context.Context, project string) ([]CustomCommand, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, project, name, command FROM custom_commands WHERE project = ? ORDER BY id`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomCommand
	for rows.Next() {
		var c CustomCommand
		if err := rows.Scan(&c.ID, &c.Project, &c.Name, &c.Command); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CustomByID mengambil satu custom command. ErrNotFound bila tidak ada.
func (s *Store) CustomByID(ctx context.Context, id int64) (CustomCommand, error) {
	var c CustomCommand
	err := s.db.QueryRowContext(ctx,
		`SELECT id, project, name, command FROM custom_commands WHERE id = ?`, id).
		Scan(&c.ID, &c.Project, &c.Name, &c.Command)
	if errors.Is(err, sql.ErrNoRows) {
		return CustomCommand{}, ErrNotFound
	}
	return c, err
}
