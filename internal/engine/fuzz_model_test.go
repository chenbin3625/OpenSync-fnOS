package engine

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"path"
	"sort"
	"strings"
	"testing"
	"time"
)

// --- Simulated Provider Profiles ---

type simProfile struct {
	name     string
	caps     ProviderCaps
	hashAlgo string // "", "md5", "sha256"
}

var allSimProfiles = []simProfile{
	{
		name: "onedrive_gdrive",
		caps: ProviderCaps{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: true,
			ModTimeWindowSec:   1,
			CaseInsensitive:    true,
			CryptEnabled:       false,
		},
		hashAlgo: "sha256",
	},
	{
		name: "webdav",
		caps: ProviderCaps{
			HasFileID:          false,
			SupportsServerMove: true,
			SupportsSetModTime: false,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       false,
		},
		hashAlgo: "",
	},
	{
		name: "webdav_no_move",
		caps: ProviderCaps{
			HasFileID:          false,
			SupportsServerMove: false,
			SupportsSetModTime: false,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       false,
		},
		hashAlgo: "",
	},
	{
		name: "quark",
		caps: ProviderCaps{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: false,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       false,
		},
		hashAlgo: "md5",
	},
	{
		name: "crypt",
		caps: ProviderCaps{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: true,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       true,
		},
		hashAlgo: "sha256",
	},
	{
		name: "pan123",
		caps: ProviderCaps{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: false,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       false,
		},
		hashAlgo: "md5",
	},
	{
		name: "s3",
		caps: ProviderCaps{
			HasFileID:          false,
			SupportsServerMove: true,
			SupportsSetModTime: false,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       false,
		},
		hashAlgo: "md5",
	},
}

func computeSimHash(algo string, data []byte) string {
	switch algo {
	case "md5":
		s := md5.Sum(data)
		return hex.EncodeToString(s[:])
	case "sha256":
		s := sha256.Sum256(data)
		return hex.EncodeToString(s[:])
	default:
		return ""
	}
}

// --- Simulated Local POSIX Filesystem ---

type simLocalNode struct {
	entryType EntryType
	content   []byte
	mtimeNs   int64
	dev       uint64
	ino       uint64
}

type simLocalFS struct {
	nodes   map[string]*simLocalNode
	nextIno uint64
	clockNs int64
	hashAlg string
}

func newSimLocalFS(hashAlg string) *simLocalFS {
	return &simLocalFS{
		nodes:   make(map[string]*simLocalNode),
		nextIno: 100,
		clockNs: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano(),
		hashAlg: hashAlg,
	}
}

func (fs *simLocalFS) tick() int64 {
	fs.clockNs += 3 * int64(time.Second)
	return fs.clockNs
}

func (fs *simLocalFS) allocIno() uint64 {
	fs.nextIno++
	return fs.nextIno
}

func (fs *simLocalFS) mkdir(p string) error {
	p = NormalizeRelPath(p)
	if p == "" {
		return nil
	}
	if cur, ok := fs.nodes[p]; ok {
		if cur.entryType == EntryDir {
			return nil
		}
		return fmt.Errorf("local mkdir %q: file exists", p)
	}
	if par := ParentPath(p); par != "" {
		pn, ok := fs.nodes[par]
		if !ok || pn.entryType != EntryDir {
			return fmt.Errorf("local mkdir %q: parent %q missing", p, par)
		}
	}
	fs.nodes[p] = &simLocalNode{entryType: EntryDir, dev: 1, ino: fs.allocIno(), mtimeNs: fs.tick()}
	return nil
}

func (fs *simLocalFS) mkdirAll(p string) error {
	p = NormalizeRelPath(p)
	if p == "" {
		return nil
	}
	for _, anc := range AncestorDirs(p) {
		if err := fs.mkdir(anc); err != nil {
			return err
		}
	}
	return fs.mkdir(p)
}

func (fs *simLocalFS) writeFile(p string, data []byte, mtimeNs int64, preserveIno bool) error {
	p = NormalizeRelPath(p)
	if par := ParentPath(p); par != "" {
		pn, ok := fs.nodes[par]
		if !ok || pn.entryType != EntryDir {
			return fmt.Errorf("local write %q: parent %q missing", p, par)
		}
	}
	var ino uint64
	if cur, ok := fs.nodes[p]; ok {
		if cur.entryType == EntryDir {
			return fmt.Errorf("local write %q: is a directory", p)
		}
		if preserveIno {
			ino = cur.ino
		}
	}
	if ino == 0 {
		ino = fs.allocIno()
	}
	if mtimeNs == 0 {
		mtimeNs = fs.tick()
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	fs.nodes[p] = &simLocalNode{
		entryType: EntryFile,
		content:   cp,
		mtimeNs:   mtimeNs,
		dev:       1,
		ino:       ino,
	}
	return nil
}

func (fs *simLocalFS) rename(src, dst string) error {
	src = NormalizeRelPath(src)
	dst = NormalizeRelPath(dst)
	node, ok := fs.nodes[src]
	if !ok {
		return fmt.Errorf("local rename %q -> %q: src missing", src, dst)
	}
	if par := ParentPath(dst); par != "" {
		pn, ok := fs.nodes[par]
		if !ok || pn.entryType != EntryDir {
			return fmt.Errorf("local rename %q -> %q: dst parent %q missing", src, dst, par)
		}
	}
	if existing, exists := fs.nodes[dst]; exists {
		if existing.entryType == EntryDir && fs.hasChildren(dst) {
			return fmt.Errorf("local rename %q -> %q: dst dir not empty", src, dst)
		}
		if existing.entryType != node.entryType {
			return fmt.Errorf("local rename %q -> %q: type conflict", src, dst)
		}
	}
	if node.entryType == EntryFile {
		delete(fs.nodes, src)
		fs.nodes[dst] = node
		return nil
	}
	// Directory rename moves all descendants cleanly.
	prefix := src + "/"
	toMove := make(map[string]*simLocalNode)
	for k, v := range fs.nodes {
		if k == src || strings.HasPrefix(k, prefix) {
			toMove[k] = v
		}
	}
	for k := range toMove {
		delete(fs.nodes, k)
	}
	for k, v := range toMove {
		var nk string
		if k == src {
			nk = dst
		} else {
			nk = dst + strings.TrimPrefix(k, src)
		}
		fs.nodes[nk] = v
	}
	return nil
}

func (fs *simLocalFS) deleteFile(p string) error {
	p = NormalizeRelPath(p)
	n, ok := fs.nodes[p]
	if !ok {
		return fmt.Errorf("local delete %q: missing", p)
	}
	if n.entryType != EntryFile {
		return fmt.Errorf("local delete %q: is dir", p)
	}
	delete(fs.nodes, p)
	return nil
}

func (fs *simLocalFS) hasChildren(dir string) bool {
	prefix := dir + "/"
	for k := range fs.nodes {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (fs *simLocalFS) rmdir(p string) error {
	p = NormalizeRelPath(p)
	n, ok := fs.nodes[p]
	if !ok {
		return fmt.Errorf("local rmdir %q: missing", p)
	}
	if n.entryType != EntryDir {
		return fmt.Errorf("local rmdir %q: not dir", p)
	}
	if fs.hasChildren(p) {
		return fmt.Errorf("local rmdir %q: directory not empty", p)
	}
	delete(fs.nodes, p)
	return nil
}

func (fs *simLocalFS) removeAll(p string) {
	p = NormalizeRelPath(p)
	prefix := p + "/"
	for k := range fs.nodes {
		if k == p || strings.HasPrefix(k, prefix) {
			delete(fs.nodes, k)
		}
	}
}

func (fs *simLocalFS) stat(p string) (LocalEntry, bool) {
	n, ok := fs.nodes[p]
	if !ok {
		return LocalEntry{}, false
	}
	e := LocalEntry{
		RelPath:   p,
		EntryType: n.entryType,
		ModTimeNs: n.mtimeNs,
		Dev:       n.dev,
		Ino:       n.ino,
	}
	if n.entryType == EntryFile {
		e.Size = int64(len(n.content))
		if fs.hashAlg != "" {
			e.HashAlgo = fs.hashAlg
			e.Hash = computeSimHash(fs.hashAlg, n.content)
		}
	}
	return e, true
}

func (fs *simLocalFS) scan(ignore *IgnoreMatcher) map[string]LocalEntry {
	out := make(map[string]LocalEntry, len(fs.nodes))
	for p, n := range fs.nodes {
		if ignore != nil && ignore.Match(p, n.entryType == EntryDir) {
			continue
		}
		e, _ := fs.stat(p)
		out[p] = e
	}
	return out
}

// --- Simulated Remote Cloud Storage (supports Crypt, CaseInsensitive, Non-Writable Mtime) ---

type simRemoteNode struct {
	relPath   string
	entryType EntryType
	remoteID  string
	rawBytes  []byte // plaintext if !CryptEnabled, ciphertext if CryptEnabled
	mtimeNs   int64
	etag      string
}

type simRemoteFS struct {
	profile   simProfile
	nodes     map[string]*simRemoteNode // key is exact path or lowercase when CaseInsensitive
	nextID    int
	nextEtag  int
	nextNonce uint64
	clockNs   int64
}

func newSimRemoteFS(profile simProfile) *simRemoteFS {
	return &simRemoteFS{
		profile: profile,
		nodes:   make(map[string]*simRemoteNode),
		clockNs: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).UnixNano(), // intentionally skewed from local!
	}
}

func (r *simRemoteFS) key(p string) string {
	p = NormalizeRelPath(p)
	if r.profile.caps.CaseInsensitive {
		return strings.ToLower(p)
	}
	return p
}

func (r *simRemoteFS) tick() int64 {
	r.clockNs += 17 * int64(time.Second)
	return r.clockNs
}

func (r *simRemoteFS) allocID() string {
	if !r.profile.caps.HasFileID {
		return ""
	}
	r.nextID++
	return fmt.Sprintf("rid-%d", r.nextID)
}

func (r *simRemoteFS) allocETag() string {
	r.nextEtag++
	return fmt.Sprintf(`"et-%d"`, r.nextEtag)
}

// Authentic rclone crypt geometry: 32-byte header (magic + random nonce) +
// encrypted payload + 16-byte MAC per 64 KiB block (0-byte file => 32 bytes).
func (r *simRemoteFS) encrypt(plain []byte) []byte {
	r.nextNonce++
	nonce := r.nextNonce
	header := make([]byte, 32)
	copy(header[:8], "RCLONE00")
	for i := 0; i < 8; i++ {
		header[8+i] = byte(nonce >> (i * 8))
	}
	blocks := (len(plain) + 65535) / 65536
	out := make([]byte, 0, 32+len(plain)+blocks*16)
	out = append(out, header...)
	for b := 0; b < blocks; b++ {
		start := b * 65536
		end := start + 65536
		if end > len(plain) {
			end = len(plain)
		}
		chunk := plain[start:end]
		enc := make([]byte, len(chunk))
		for i, by := range chunk {
			enc[i] = by ^ byte(nonce+uint64(start+i))
		}
		h := sha256.New()
		h.Write(header[:16])
		h.Write(enc)
		mac := h.Sum(nil)
		out = append(out, mac[:16]...)
		out = append(out, enc...)
	}
	return out
}

func (r *simRemoteFS) decrypt(cipher []byte) ([]byte, error) {
	if len(cipher) < 32 || string(cipher[:8]) != "RCLONE00" {
		return nil, fmt.Errorf("corrupt crypt header (len=%d)", len(cipher))
	}
	var nonce uint64
	for i := 0; i < 8; i++ {
		nonce |= uint64(cipher[8+i]) << (i * 8)
	}
	rest := cipher[32:]
	var plain []byte
	offset := 0
	for len(rest) > 0 {
		if len(rest) < 16 {
			return nil, fmt.Errorf("corrupt crypt block")
		}
		mac := rest[:16]
		rest = rest[16:]
		n := len(rest)
		if n > 65536 {
			n = 65536
		}
		enc := rest[:n]
		rest = rest[n:]
		h := sha256.New()
		h.Write(cipher[:16])
		h.Write(enc)
		expMac := h.Sum(nil)
		if !bytes.Equal(mac, expMac[:16]) {
			return nil, fmt.Errorf("crypt MAC mismatch")
		}
		for i, by := range enc {
			plain = append(plain, by^byte(nonce+uint64(offset+i)))
		}
		offset += n
	}
	return plain, nil
}

func (r *simRemoteFS) mkdir(p string) error {
	p = NormalizeRelPath(p)
	if p == "" {
		return nil
	}
	k := r.key(p)
	if cur, ok := r.nodes[k]; ok {
		if cur.entryType == EntryDir && cur.relPath == p {
			return nil
		}
		return fmt.Errorf("remote mkdir %q: collision with %q (%s)", p, cur.relPath, cur.entryType)
	}
	if par := ParentPath(p); par != "" {
		pn, ok := r.nodes[r.key(par)]
		if !ok || pn.entryType != EntryDir {
			return fmt.Errorf("remote mkdir %q: parent %q missing", p, par)
		}
	}
	r.nodes[k] = &simRemoteNode{
		relPath:   p,
		entryType: EntryDir,
		remoteID:  r.allocID(),
		mtimeNs:   r.tick(),
		etag:      r.allocETag(),
	}
	return nil
}

func (r *simRemoteFS) mkdirAll(p string) error {
	p = NormalizeRelPath(p)
	if p == "" {
		return nil
	}
	for _, anc := range AncestorDirs(p) {
		if err := r.mkdir(anc); err != nil {
			return err
		}
	}
	return r.mkdir(p)
}

func (r *simRemoteFS) putFile(p string, plaintext []byte, requestedMtimeNs int64) error {
	p = NormalizeRelPath(p)
	if par := ParentPath(p); par != "" {
		pn, ok := r.nodes[r.key(par)]
		if !ok || pn.entryType != EntryDir {
			return fmt.Errorf("remote put %q: parent %q missing", p, par)
		}
	}
	k := r.key(p)
	var rid string
	if cur, ok := r.nodes[k]; ok {
		if cur.entryType == EntryDir {
			return fmt.Errorf("remote put %q: is dir", p)
		}
		if cur.relPath != p {
			return fmt.Errorf("remote put %q: case collision with %q", p, cur.relPath)
		}
		rid = cur.remoteID
	}
	if rid == "" {
		rid = r.allocID()
	}

	var stored []byte
	if r.profile.caps.CryptEnabled {
		stored = r.encrypt(plaintext)
	} else {
		stored = make([]byte, len(plaintext))
		copy(stored, plaintext)
	}

	var mtime int64
	if r.profile.caps.SupportsSetModTime && requestedMtimeNs != 0 {
		mtime = requestedMtimeNs
	} else {
		// Server ignores client mtime and stamps its own clock (WebDAV/Quark).
		mtime = r.tick()
	}

	r.nodes[k] = &simRemoteNode{
		relPath:   p,
		entryType: EntryFile,
		remoteID:  rid,
		rawBytes:  stored,
		mtimeNs:   mtime,
		etag:      r.allocETag(),
	}
	return nil
}

func (r *simRemoteFS) getFile(p string) ([]byte, int64, error) {
	n, ok := r.nodes[r.key(p)]
	if !ok || n.entryType != EntryFile {
		return nil, 0, fmt.Errorf("remote get %q: missing", p)
	}
	if r.profile.caps.CryptEnabled {
		plain, err := r.decrypt(n.rawBytes)
		return plain, n.mtimeNs, err
	}
	cp := make([]byte, len(n.rawBytes))
	copy(cp, n.rawBytes)
	return cp, n.mtimeNs, nil
}

func (r *simRemoteFS) move(src, dst string) error {
	src = NormalizeRelPath(src)
	dst = NormalizeRelPath(dst)
	sk := r.key(src)
	dk := r.key(dst)

	node, ok := r.nodes[sk]
	if !ok {
		return fmt.Errorf("remote move %q -> %q: src missing", src, dst)
	}
	if node.relPath != src {
		return fmt.Errorf("remote move %q -> %q: case mismatch on src (%q)", src, dst, node.relPath)
	}
	if par := ParentPath(dst); par != "" {
		pn, ok := r.nodes[r.key(par)]
		if !ok || pn.entryType != EntryDir {
			return fmt.Errorf("remote move %q -> %q: dst parent %q missing", src, dst, par)
		}
	}
	// Strict: destination MUST NOT already exist (including case-only same key!).
	if existing, exists := r.nodes[dk]; exists {
		return fmt.Errorf("remote move %q -> %q: dst already occupied by %q", src, dst, existing.relPath)
	}

	if node.entryType == EntryFile {
		delete(r.nodes, sk)
		node.relPath = dst
		r.nodes[dk] = node
		return nil
	}

	// Directory move.
	prefix := src + "/"
	var moved []*simRemoteNode
	var oldKeys []string
	for k, v := range r.nodes {
		if k == sk || strings.HasPrefix(v.relPath, prefix) {
			moved = append(moved, v)
			oldKeys = append(oldKeys, k)
		}
	}
	for _, k := range oldKeys {
		delete(r.nodes, k)
	}
	for _, v := range moved {
		if v.relPath == src {
			v.relPath = dst
		} else {
			v.relPath = dst + strings.TrimPrefix(v.relPath, src)
		}
		r.nodes[r.key(v.relPath)] = v
	}
	return nil
}

func (r *simRemoteFS) deleteFile(p string) error {
	k := r.key(p)
	n, ok := r.nodes[k]
	if !ok {
		return fmt.Errorf("remote delete %q: missing", p)
	}
	if n.entryType != EntryFile {
		return fmt.Errorf("remote delete %q: is dir", p)
	}
	delete(r.nodes, k)
	return nil
}

func (r *simRemoteFS) hasChildren(dir string) bool {
	prefix := r.key(dir) + "/"
	for k := range r.nodes {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (r *simRemoteFS) rmdir(p string) error {
	k := r.key(p)
	n, ok := r.nodes[k]
	if !ok {
		return fmt.Errorf("remote rmdir %q: missing", p)
	}
	if n.entryType != EntryDir {
		return fmt.Errorf("remote rmdir %q: not dir", p)
	}
	if r.hasChildren(p) {
		return fmt.Errorf("remote rmdir %q: directory not empty", p)
	}
	delete(r.nodes, k)
	return nil
}

func (r *simRemoteFS) removeAll(p string) {
	k := r.key(p)
	prefix := k + "/"
	for nk := range r.nodes {
		if nk == k || strings.HasPrefix(nk, prefix) {
			delete(r.nodes, nk)
		}
	}
}

func (r *simRemoteFS) stat(p string) (RemoteEntry, bool) {
	n, ok := r.nodes[r.key(p)]
	if !ok {
		return RemoteEntry{}, false
	}
	e := RemoteEntry{
		RelPath:   n.relPath,
		EntryType: n.entryType,
		RemoteID:  n.remoteID,
		ModTimeNs: n.mtimeNs,
		ETag:      n.etag,
	}
	if n.entryType == EntryFile {
		e.Size = int64(len(n.rawBytes))
		if r.profile.hashAlgo != "" {
			e.HashAlgo = r.profile.hashAlgo
			e.Hash = computeSimHash(r.profile.hashAlgo, n.rawBytes)
		}
	}
	return e, true
}

func (r *simRemoteFS) scan(ignore *IgnoreMatcher) map[string]RemoteEntry {
	out := make(map[string]RemoteEntry, len(r.nodes))
	for _, n := range r.nodes {
		if ignore != nil && ignore.Match(n.relPath, n.entryType == EntryDir) {
			continue
		}
		e, _ := r.stat(n.relPath)
		out[n.relPath] = e
	}
	return out
}

// --- Simulated Executor with Per-Action Atomic Baseline Commit & Crash Injection ---

type simEngine struct {
	profile      simProfile
	deletePolicy DeletePolicy
	ignore       *IgnoreMatcher
	local        *simLocalFS
	remote       *simRemoteFS
	baseline     map[string]BaselineEntry
	now          time.Time
	tmpSeq       int
}

func newSimEngine(profile simProfile, deletePolicy DeletePolicy) *simEngine {
	return &simEngine{
		profile:      profile,
		deletePolicy: deletePolicy,
		ignore:       NewIgnoreMatcher(DefaultIgnoreRules()),
		local:        newSimLocalFS(profile.hashAlgo),
		remote:       newSimRemoteFS(profile),
		baseline:     make(map[string]BaselineEntry),
		now:          time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC),
	}
}

func (s *simEngine) diffOpts() DiffOptions {
	s.now = s.now.Add(2 * time.Second)
	return DiffOptions{
		Mode:                  ModeBidirectional,
		ConflictPolicy:        ConflictKeepBothRenameLocal,
		DeletePolicy:          s.deletePolicy,
		Caps:                  s.profile.caps,
		Ignore:                s.ignore,
		BypassMassDeleteGuard: true, // tested separately in unit tests
		Now:                   s.now,
	}
}

func (s *simEngine) commitBaselineFromBoth(p string) {
	loc, okL := s.local.stat(p)
	rem, okR := s.remote.stat(p)
	if !okL || !okR {
		return
	}
	s.baseline[p] = BaselineEntry{
		RelPath:         p,
		EntryType:       loc.EntryType,
		Size:            loc.Size,
		LocalModTimeNs:  loc.ModTimeNs,
		LocalDev:        loc.Dev,
		LocalIno:        loc.Ino,
		LocalHashAlgo:   loc.HashAlgo,
		LocalHash:       loc.Hash,
		RemoteID:        rem.RemoteID,
		RemoteSize:      rem.Size,
		RemoteModTimeNs: rem.ModTimeNs,
		RemoteHashAlgo:  rem.HashAlgo,
		RemoteHash:      rem.Hash,
		RemoteETag:      rem.ETag,
		SyncedAt:        s.now.Unix(),
	}
}

func (s *simEngine) downloadAtomic(p string) error {
	plain, remMtime, err := s.remote.getFile(p)
	if err != nil {
		return err
	}
	s.tmpSeq++
	tmpName := fmt.Sprintf("%sdl.%d", TempPrefix, s.tmpSeq)
	tmpPath := tmpName
	if par := ParentPath(p); par != "" {
		tmpPath = par + "/" + tmpName
	}
	// Preserve mtime if remote supports it, else stamp local clock.
	mtime := remMtime
	if !s.profile.caps.SupportsSetModTime {
		mtime = 0
	}
	if err := s.local.writeFile(tmpPath, plain, mtime, false); err != nil {
		return err
	}
	if err := s.local.rename(tmpPath, p); err != nil {
		return err
	}
	return nil
}

// runPass computes one diff and executes actions. If crashAt >= 0, aborts
// after executing crashAt actions (and optionally mid-conflict when crashMidConflict is true).
func (s *simEngine) runPass(crashAt int, crashMidConflict int) (DiffResult, bool, error) {
	locSnap := s.local.scan(s.ignore)
	remSnap := s.remote.scan(s.ignore)
	res := ComputeDiff(s.baseline, locSnap, remSnap, s.diffOpts())

	// Apply zero-transfer baseline convergences first.
	for _, delPath := range res.BaselineDeletes {
		delete(s.baseline, delPath)
	}
	for _, upd := range res.BaselineUpdates {
		s.baseline[upd.RelPath] = upd
	}

	if len(res.Actions) == 0 {
		return res, false, nil
	}

	for idx, a := range res.Actions {
		if crashAt >= 0 && idx == crashAt {
			return res, true, nil
		}
		switch a.Type {
		case ActionMkdirLocal:
			if err := s.local.mkdir(a.RelPath); err != nil {
				return res, false, err
			}
			s.commitBaselineFromBoth(a.RelPath)

		case ActionMkdirRemote:
			if err := s.remote.mkdir(a.RelPath); err != nil {
				return res, false, err
			}
			s.commitBaselineFromBoth(a.RelPath)

		case ActionMoveLocal:
			if err := s.local.rename(a.RelPath, a.TargetPath); err != nil {
				return res, false, err
			}
			if !a.IsTempMove {
				if a.EntryType == EntryDir {
					prefix := a.RelPath + "/"
					for k := range s.baseline {
						if k == a.RelPath || strings.HasPrefix(k, prefix) {
							delete(s.baseline, k)
						}
					}
				} else if a.FromTempMove {
					if a.OriginalSource != "" && a.OriginalSource != a.TargetPath {
						// Only remove old source baseline if nothing occupies it yet.
						if _, stillLocal := s.local.nodes[a.OriginalSource]; !stillLocal {
							delete(s.baseline, a.OriginalSource)
						}
					}
				} else {
					delete(s.baseline, a.RelPath)
				}
				s.commitBaselineFromBoth(a.TargetPath)
			}

		case ActionMoveRemote:
			if err := s.remote.move(a.RelPath, a.TargetPath); err != nil {
				return res, false, err
			}
			if !a.IsTempMove {
				if a.FromTempMove {
					if a.OriginalSource != "" && a.OriginalSource != a.TargetPath {
						if _, stillRem := s.remote.nodes[s.remote.key(a.OriginalSource)]; !stillRem {
							delete(s.baseline, a.OriginalSource)
						}
					}
				} else {
					delete(s.baseline, a.RelPath)
				}
				s.commitBaselineFromBoth(a.TargetPath)
			}

		case ActionUpload:
			node, ok := s.local.nodes[a.RelPath]
			if !ok || node.entryType != EntryFile {
				return res, false, fmt.Errorf("upload %q: local file missing", a.RelPath)
			}
			if err := s.remote.putFile(a.RelPath, node.content, node.mtimeNs); err != nil {
				return res, false, err
			}
			s.commitBaselineFromBoth(a.RelPath)

		case ActionDownload:
			if err := s.downloadAtomic(a.RelPath); err != nil {
				return res, false, err
			}
			s.commitBaselineFromBoth(a.RelPath)

		case ActionConflictKeepBoth:
			// Step 1: Rename local item to conflict copy path.
			if err := s.local.rename(a.RelPath, a.TargetPath); err != nil {
				return res, false, err
			}
			// If local was a directory, clear old baseline subtree under a.RelPath.
			if a.LocalSideEntryType == EntryDir {
				prefix := a.RelPath + "/"
				for k := range s.baseline {
					if k == a.RelPath || strings.HasPrefix(k, prefix) {
						delete(s.baseline, k)
					}
				}
			}
			if crashMidConflict == 1 {
				return res, true, nil
			}
			// Step 2: If local item is a file, upload conflict copy and commit its baseline.
			if a.LocalSideEntryType != EntryDir {
				node, ok := s.local.nodes[a.TargetPath]
				if !ok {
					return res, false, fmt.Errorf("conflict upload %q: missing", a.TargetPath)
				}
				if err := s.remote.putFile(a.TargetPath, node.content, node.mtimeNs); err != nil {
					return res, false, err
				}
				s.commitBaselineFromBoth(a.TargetPath)
			}
			if crashMidConflict == 2 {
				return res, true, nil
			}
			// Step 3: Materialize remote's version at original path a.RelPath.
			if a.RemoteSideEntryType == EntryDir {
				if err := s.local.mkdir(a.RelPath); err != nil {
					return res, false, err
				}
			} else {
				if err := s.downloadAtomic(a.RelPath); err != nil {
					return res, false, err
				}
			}
			s.commitBaselineFromBoth(a.RelPath)

		case ActionDeleteLocal:
			if a.EntryType == EntryDir {
				if err := s.local.rmdir(a.RelPath); err != nil {
					return res, false, err
				}
			} else {
				if err := s.local.deleteFile(a.RelPath); err != nil {
					return res, false, err
				}
			}
			delete(s.baseline, a.RelPath)

		case ActionTrashLocal:
			// If a previous trash file occupied the exact same path (or dir/file type changed),
			// append a unique suffix inside the ignored trash directory.
			dst := a.TargetPath
			if _, exists := s.local.nodes[dst]; exists {
				s.tmpSeq++
				dst = fmt.Sprintf("%s.%d", dst, s.tmpSeq)
			}
			// Ensure trash ancestors exist even if an earlier trashed file had the same dir name.
			for _, anc := range AncestorDirs(dst) {
				if n, ok := s.local.nodes[anc]; ok && n.entryType == EntryFile {
					s.tmpSeq++
					dst = fmt.Sprintf("%s/%d_%s", TrashDir, s.tmpSeq, path.Base(a.RelPath))
					break
				}
			}
			if err := s.local.mkdirAll(ParentPath(dst)); err != nil {
				return res, false, err
			}
			if err := s.local.rename(a.RelPath, dst); err != nil {
				return res, false, err
			}
			delete(s.baseline, a.RelPath)

		case ActionDeleteRemote:
			if a.EntryType == EntryDir {
				if err := s.remote.rmdir(a.RelPath); err != nil {
					return res, false, err
				}
			} else {
				if err := s.remote.deleteFile(a.RelPath); err != nil {
					return res, false, err
				}
			}
			delete(s.baseline, a.RelPath)

		default:
			return res, false, fmt.Errorf("unknown action type %q", a.Type)
		}
	}

	return res, false, nil
}

// --- Randomized Model-Based Fuzz Harness ---

var (
	simDirs  = []string{"", "docs", "photos", "work/sub", "archive"}
	simNames = []string{"alpha.txt", "beta.bin", "gamma.md", "delta.jpg", "epsilon", "zeta.dat", "item"}
)

func pickPath(rng *rand.Rand) string {
	d := simDirs[rng.Intn(len(simDirs))]
	n := simNames[rng.Intn(len(simNames))]
	if d == "" {
		return n
	}
	return d + "/" + n
}

func makePayload(rng *rand.Rand, tag string) []byte {
	// Include unique tag + variable random bytes (including occasional empty 0-byte or multi-block >64KB).
	r := rng.Intn(100)
	if r < 5 {
		return []byte{} // empty file (not tracked as unique tag)
	}
	extraLen := rng.Intn(128)
	if r >= 96 {
		extraLen = 70000 // > 64 KiB to test multi-block crypt encryption/MAC!
	}
	buf := make([]byte, len(tag)+extraLen)
	copy(buf, tag)
	for i := len(tag); i < len(buf); i++ {
		buf[i] = byte('a' + (i+rng.Intn(26))%26)
	}
	return buf
}

func TestRandomizedSyncModel(t *testing.T) {
	const scenariosPerProfile = 100 // 5 profiles * 100 = 500 randomized multi-round scenarios!
	const roundsPerScenario = 5

	totalScenarios := 0
	totalRounds := 0
	totalCrashes := 0

	for pIdx, profile := range allSimProfiles {
		profile := profile
		pIdx := pIdx
		t.Run(profile.name, func(t *testing.T) {
			for sIdx := 0; sIdx < scenariosPerProfile; sIdx++ {
				seed := int64(pIdx*100000 + sIdx + 1)
				rng := rand.New(rand.NewSource(seed))
				delPolicy := DeletePropagate
				if sIdx%4 == 0 {
					delPolicy = DeleteTrashLocal
				}
				eng := newSimEngine(profile, delPolicy)
				totalScenarios++

				payloadSeq := 0
				nextPayload := func(side string, round int) ([]byte, string) {
					payloadSeq++
					tag := fmt.Sprintf("<<P:%d:%d:%s:%d>>", seed, round, side, payloadSeq)
					data := makePayload(rng, tag)
					if len(data) == 0 {
						return data, ""
					}
					return data, string(data)
				}

				for round := 0; round < roundsPerScenario; round++ {
					totalRounds++
					// Track payloads written in this round per side (keyed by current path).
					// If a side overwrites or deletes its own file before sync starts, update map.
					localWritten := make(map[string]string)
					remoteWritten := make(map[string]string)

					// Apply 3..9 random mutations on LOCAL.
					nLocalOps := 3 + rng.Intn(7)
					for op := 0; op < nLocalOps; op++ {
						mutateLocal(rng, eng, localWritten, func() ([]byte, string) {
							return nextPayload("L", round)
						})
					}

					// Apply 3..9 random mutations on REMOTE.
					nRemoteOps := 3 + rng.Intn(7)
					for op := 0; op < nRemoteOps; op++ {
						mutateRemote(rng, eng, remoteWritten, func() ([]byte, string) {
							return nextPayload("R", round)
						})
					}

					// Collect all surviving unique payloads written in this round across BOTH sides.
					expectedPayloads := make(map[string]string) // payload -> origin description
					for p, pl := range localWritten {
						if pl != "" {
							expectedPayloads[pl] = fmt.Sprintf("local:%s", p)
						}
					}
					for p, pl := range remoteWritten {
						if pl != "" {
							expectedPayloads[pl] = fmt.Sprintf("remote:%s", p)
						}
					}

					// Inject 0, 1, or 2 mid-run crashes (~60% of rounds crash at least once!).
					crashesToInject := 0
					if rng.Intn(100) < 60 {
						crashesToInject = 1 + rng.Intn(2)
					}

					converged := false
					for pass := 0; pass < 12; pass++ {
						crashAt := -1
						crashMidConflict := 0
						if crashesToInject > 0 {
							crashesToInject--
							if rng.Intn(4) == 0 {
								crashMidConflict = 1 + rng.Intn(2)
							} else {
								crashAt = rng.Intn(5)
							}
						}

						res, crashed, err := eng.runPass(crashAt, crashMidConflict)
						if err != nil {
							t.Fatalf("seed=%d profile=%s round=%d pass=%d executor error: %v\nactions=%+v",
								seed, profile.name, round, pass, err, res.Actions)
						}
						if crashed {
							totalCrashes++
							continue
						}
						if len(res.Actions) == 0 && len(res.BaselineUpdates) == 0 && len(res.BaselineDeletes) == 0 {
							converged = true
							break
						}
					}
					if !converged {
						t.Fatalf("seed=%d profile=%s round=%d did NOT converge within 12 passes!", seed, profile.name, round)
					}

					// INVARIANT 1: Idempotency — follow-up diff MUST emit 0 actions, 0 conflicts, 0 baseline updates/deletes.
					followUp := ComputeDiff(eng.baseline, eng.local.scan(eng.ignore), eng.remote.scan(eng.ignore), eng.diffOpts())
					if len(followUp.Actions) != 0 || len(followUp.Conflicts) != 0 || len(followUp.BaselineUpdates) != 0 || len(followUp.BaselineDeletes) != 0 {
						t.Fatalf("INVARIANT 1 (Idempotency) VIOLATED seed=%d profile=%s round=%d:\nactions=%+v\nconflicts=%+v\nupd=%+v\ndel=%+v",
							seed, profile.name, round, followUp.Actions, followUp.Conflicts, followUp.BaselineUpdates, followUp.BaselineDeletes)
					}

					// INVARIANT 2: Convergence — non-ignored local & remote trees and file bytes match 100%!
					locFiles, locDirs := snapshotPlaintextLocal(eng.local, eng.ignore)
					remFiles, remDirs, err := snapshotPlaintextRemote(eng.remote, eng.ignore)
					if err != nil {
						t.Fatalf("seed=%d profile=%s round=%d remote decrypt error: %v", seed, profile.name, round, err)
					}
					if !sameStringSet(locDirs, remDirs) {
						t.Fatalf("INVARIANT 2 (Dir Convergence) VIOLATED seed=%d profile=%s round=%d:\nlocal dirs=%v\nremote dirs=%v",
							seed, profile.name, round, sortedKeys(locDirs), sortedKeys(remDirs))
					}
					if len(locFiles) != len(remFiles) {
						t.Fatalf("INVARIANT 2 (File Count Convergence) VIOLATED seed=%d profile=%s round=%d:\nlocal=%v\nremote=%v",
							seed, profile.name, round, sortedMapKeys(locFiles), sortedMapKeys(remFiles))
					}
					for p, lb := range locFiles {
						rb, ok := remFiles[p]
						if !ok {
							t.Fatalf("INVARIANT 2 (Missing Remote File) seed=%d profile=%s round=%d path=%q", seed, profile.name, round, p)
						}
						if !bytes.Equal(lb, rb) {
							t.Fatalf("INVARIANT 2 (Byte Mismatch) seed=%d profile=%s round=%d path=%q localLen=%d remoteLen=%d",
								seed, profile.name, round, p, len(lb), len(rb))
						}
					}

					// INVARIANT 3: No silent data loss — EVERY surviving written payload from this round exists byte-for-byte!
					if len(expectedPayloads) > 0 {
						surviving := make(map[string]bool, len(locFiles))
						for _, b := range locFiles {
							surviving[string(b)] = true
						}
						for pl, origin := range expectedPayloads {
							if !surviving[pl] {
								t.Fatalf("INVARIANT 3 (Silent Data Loss) VIOLATED seed=%d profile=%s round=%d lost payload from %s (prefix=%q)\nsurviving files=%v",
									seed, profile.name, round, origin, pl[:min(40, len(pl))], sortedMapKeys(locFiles))
							}
						}
					}
				}
			}
		})
	}

	t.Logf("Randomized model test passed: %d scenarios, %d concurrent rounds, %d mid-run crash recoveries across %d provider profiles",
		totalScenarios, totalRounds, totalCrashes, len(allSimProfiles))
}

func mutateLocal(rng *rand.Rand, eng *simEngine, written map[string]string, genPayload func() ([]byte, string)) {
	fs := eng.local
	// List current non-ignored files and dirs deterministically.
	var files, dirs []string
	for p, n := range fs.nodes {
		if eng.ignore.Match(p, n.entryType == EntryDir) {
			continue
		}
		if n.entryType == EntryFile {
			files = append(files, p)
		} else {
			dirs = append(dirs, p)
		}
	}
	sort.Strings(files)
	sort.Strings(dirs)

	switch rng.Intn(11) {
	case 0, 1, 2: // Create or overwrite file
		p := pickPath(rng)
		// Avoid creating a file under an existing file ancestor.
		for _, anc := range AncestorDirs(p) {
			if n, ok := fs.nodes[anc]; ok && n.entryType == EntryFile {
				return
			}
		}
		if n, ok := fs.nodes[p]; ok && n.entryType == EntryDir {
			return
		}
		// Avoid case-insensitive same-side duplicates on CaseInsensitive profile so local stays valid for remote.
		if eng.profile.caps.CaseInsensitive && localHasOtherCase(fs, p) {
			return
		}
		if err := fs.mkdirAll(ParentPath(p)); err != nil {
			return
		}
		data, pl := genPayload()
		preserveIno := rng.Intn(2) == 0
		if err := fs.writeFile(p, data, 0, preserveIno); err == nil {
			written[p] = pl
		}

	case 3: // Modify existing file in-place (or mtime-only touch!)
		if len(files) == 0 {
			return
		}
		p := files[rng.Intn(len(files))]
		if rng.Intn(4) == 0 {
			// Mtime-only touch (content unchanged -> tests Level 1 hash fast-path).
			fs.nodes[p].mtimeNs = fs.tick()
			return
		}
		data, pl := genPayload()
		if err := fs.writeFile(p, data, 0, rng.Intn(2) == 0); err == nil {
			written[p] = pl
		}

	case 4: // Delete existing file
		if len(files) == 0 {
			return
		}
		p := files[rng.Intn(len(files))]
		if err := fs.deleteFile(p); err == nil {
			delete(written, p)
		}

	case 5: // Rename / move existing file to a free path
		if len(files) == 0 {
			return
		}
		src := files[rng.Intn(len(files))]
		dst := pickPath(rng)
		if src == dst {
			return
		}
		if _, exists := fs.nodes[dst]; exists {
			return
		}
		for _, anc := range AncestorDirs(dst) {
			if n, ok := fs.nodes[anc]; ok && n.entryType == EntryFile {
				return
			}
		}
		if eng.profile.caps.CaseInsensitive && localHasOtherCaseExcept(fs, dst, src) {
			return
		}
		if err := fs.mkdirAll(ParentPath(dst)); err != nil {
			return
		}
		if err := fs.rename(src, dst); err == nil {
			if pl, ok := written[src]; ok {
				delete(written, src)
				written[dst] = pl
			}
		}

	case 6: // Swap two files A <-> B (exercises cycle breaking!)
		if len(files) < 2 {
			return
		}
		i := rng.Intn(len(files))
		j := rng.Intn(len(files) - 1)
		if j >= i {
			j++
		}
		a, b := files[i], files[j]
		tmp := ".local_user_swap_tmp"
		if err := fs.rename(a, tmp); err != nil {
			return
		}
		_ = fs.rename(b, a)
		_ = fs.rename(tmp, b)
		plA, okA := written[a]
		plB, okB := written[b]
		delete(written, a)
		delete(written, b)
		if okA {
			written[b] = plA
		}
		if okB {
			written[a] = plB
		}

	case 7: // Case-only file rename on CaseInsensitive profile (or create empty dir)
		if eng.profile.caps.CaseInsensitive && len(files) > 0 {
			src := files[rng.Intn(len(files))]
			base := path.Base(src)
			toggled := toggleFirstLetterCase(base)
			if toggled != base {
				dst := toggled
				if par := ParentPath(src); par != "" {
					dst = par + "/" + toggled
				}
				if _, exists := fs.nodes[dst]; !exists {
					if err := fs.rename(src, dst); err == nil {
						if pl, ok := written[src]; ok {
							delete(written, src)
							written[dst] = pl
						}
					}
					return
				}
			}
		}
		d := simDirs[1+rng.Intn(len(simDirs)-1)]
		_ = fs.mkdirAll(d)

	case 8: // Delete a directory tree (empty or non-empty)
		if len(dirs) == 0 {
			return
		}
		d := dirs[rng.Intn(len(dirs))]
		fs.removeAll(d)
		prefix := d + "/"
		for k := range written {
			if k == d || strings.HasPrefix(k, prefix) {
				delete(written, k)
			}
		}

	case 9: // Replace file with directory (containing a new file!)
		if len(files) == 0 {
			return
		}
		p := files[rng.Intn(len(files))]
		if err := fs.deleteFile(p); err != nil {
			return
		}
		delete(written, p)
		if err := fs.mkdir(p); err != nil {
			return
		}
		child := p + "/inside.txt"
		data, pl := genPayload()
		if err := fs.writeFile(child, data, 0, false); err == nil {
			written[child] = pl
		}

	case 10: // Replace directory with a regular file!
		if len(dirs) == 0 {
			return
		}
		d := dirs[rng.Intn(len(dirs))]
		fs.removeAll(d)
		prefix := d + "/"
		for k := range written {
			if k == d || strings.HasPrefix(k, prefix) {
				delete(written, k)
			}
		}
		data, pl := genPayload()
		if err := fs.writeFile(d, data, 0, false); err == nil {
			written[d] = pl
		}
	}
}

func mutateRemote(rng *rand.Rand, eng *simEngine, written map[string]string, genPayload func() ([]byte, string)) {
	r := eng.remote
	var files, dirs []string
	for _, n := range r.nodes {
		if eng.ignore.Match(n.relPath, n.entryType == EntryDir) {
			continue
		}
		if n.entryType == EntryFile {
			files = append(files, n.relPath)
		} else {
			dirs = append(dirs, n.relPath)
		}
	}
	sort.Strings(files)
	sort.Strings(dirs)

	switch rng.Intn(10) {
	case 0, 1, 2: // Create or overwrite file on remote
		p := pickPath(rng)
		for _, anc := range AncestorDirs(p) {
			if n, ok := r.nodes[r.key(anc)]; ok && n.entryType == EntryFile {
				return
			}
		}
		if n, ok := r.nodes[r.key(p)]; ok && (n.entryType == EntryDir || n.relPath != p) {
			return
		}
		if err := r.mkdirAll(ParentPath(p)); err != nil {
			return
		}
		data, pl := genPayload()
		if err := r.putFile(p, data, r.tick()); err == nil {
			written[p] = pl
		}

	case 3: // Modify existing remote file
		if len(files) == 0 {
			return
		}
		p := files[rng.Intn(len(files))]
		data, pl := genPayload()
		if err := r.putFile(p, data, r.tick()); err == nil {
			written[p] = pl
		}

	case 4: // Delete existing remote file
		if len(files) == 0 {
			return
		}
		p := files[rng.Intn(len(files))]
		if err := r.deleteFile(p); err == nil {
			delete(written, p)
		}

	case 5: // Move/rename existing remote file
		if len(files) == 0 {
			return
		}
		src := files[rng.Intn(len(files))]
		dst := pickPath(rng)
		if src == dst || r.key(src) == r.key(dst) {
			return
		}
		if _, exists := r.nodes[r.key(dst)]; exists {
			return
		}
		for _, anc := range AncestorDirs(dst) {
			if n, ok := r.nodes[r.key(anc)]; ok && n.entryType == EntryFile {
				return
			}
		}
		if err := r.mkdirAll(ParentPath(dst)); err != nil {
			return
		}
		if err := r.move(src, dst); err == nil {
			if pl, ok := written[src]; ok {
				delete(written, src)
				written[dst] = pl
			}
		}

	case 6: // Swap two remote files A <-> B
		if len(files) < 2 {
			return
		}
		i := rng.Intn(len(files))
		j := rng.Intn(len(files) - 1)
		if j >= i {
			j++
		}
		a, b := files[i], files[j]
		tmp := ".remote_user_swap_tmp"
		if err := r.move(a, tmp); err != nil {
			return
		}
		_ = r.move(b, a)
		_ = r.move(tmp, b)
		plA, okA := written[a]
		plB, okB := written[b]
		delete(written, a)
		delete(written, b)
		if okA {
			written[b] = plA
		}
		if okB {
			written[a] = plB
		}

	case 7: // Delete a remote directory tree
		if len(dirs) == 0 {
			return
		}
		d := dirs[rng.Intn(len(dirs))]
		r.removeAll(d)
		prefix := d + "/"
		for k := range written {
			if k == d || strings.HasPrefix(k, prefix) {
				delete(written, k)
			}
		}

	case 8: // Replace remote file with directory + child file
		if len(files) == 0 {
			return
		}
		p := files[rng.Intn(len(files))]
		if err := r.deleteFile(p); err != nil {
			return
		}
		delete(written, p)
		if err := r.mkdir(p); err != nil {
			return
		}
		child := p + "/r_inside.txt"
		data, pl := genPayload()
		if err := r.putFile(child, data, r.tick()); err == nil {
			written[child] = pl
		}

	case 9: // Replace remote directory with a file
		if len(dirs) == 0 {
			return
		}
		d := dirs[rng.Intn(len(dirs))]
		r.removeAll(d)
		prefix := d + "/"
		for k := range written {
			if k == d || strings.HasPrefix(k, prefix) {
				delete(written, k)
			}
		}
		data, pl := genPayload()
		if err := r.putFile(d, data, r.tick()); err == nil {
			written[d] = pl
		}
	}
}

func localHasOtherCase(fs *simLocalFS, p string) bool {
	return localHasOtherCaseExcept(fs, p, "")
}

func localHasOtherCaseExcept(fs *simLocalFS, p, except string) bool {
	low := strings.ToLower(p)
	for k := range fs.nodes {
		if k == p || k == except {
			continue
		}
		if strings.ToLower(k) == low {
			return true
		}
	}
	return false
}

func toggleFirstLetterCase(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
			return string(b)
		}
		if c >= 'A' && c <= 'Z' {
			b[i] = c - 'A' + 'a'
			return string(b)
		}
	}
	return s
}

func snapshotPlaintextLocal(fs *simLocalFS, ignore *IgnoreMatcher) (map[string][]byte, map[string]bool) {
	files := make(map[string][]byte)
	dirs := make(map[string]bool)
	for p, n := range fs.nodes {
		if ignore.Match(p, n.entryType == EntryDir) {
			continue
		}
		if n.entryType == EntryDir {
			dirs[p] = true
		} else {
			files[p] = n.content
		}
	}
	return files, dirs
}

func snapshotPlaintextRemote(r *simRemoteFS, ignore *IgnoreMatcher) (map[string][]byte, map[string]bool, error) {
	files := make(map[string][]byte)
	dirs := make(map[string]bool)
	for _, n := range r.nodes {
		if ignore.Match(n.relPath, n.entryType == EntryDir) {
			continue
		}
		if n.entryType == EntryDir {
			dirs[n.relPath] = true
		} else {
			plain, _, err := r.getFile(n.relPath)
			if err != nil {
				return nil, nil, err
			}
			files[n.relPath] = plain
		}
	}
	return files, dirs, nil
}

func sameStringSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedMapKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
