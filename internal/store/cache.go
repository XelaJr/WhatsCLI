package store

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

const (
	maxCachedChats    = 64
	maxCachedChat     = 128
	maxCachedMessages = 64
)

// writeScope describes which cache domains a committed Store write invalidated.
type writeScope struct {
	all          bool
	meta         bool
	expiry       bool
	chatsList    bool
	allChats     bool
	allMessages  bool
	globalSearch bool
	chatJIDs     map[string]struct{}
	msgJIDs      map[string]struct{}
}

func (s *writeScope) isEmpty() bool {
	return !s.all && !s.meta && !s.expiry && !s.chatsList &&
		!s.allChats && !s.allMessages && !s.globalSearch &&
		len(s.chatJIDs) == 0 && len(s.msgJIDs) == 0
}

func (s *writeScope) touchesMeta() bool      { return s.all || s.meta }
func (s *writeScope) touchesExpiry() bool    { return s.all || s.expiry }
func (s *writeScope) touchesChatsList() bool { return s.all || s.meta || s.chatsList }
func (s *writeScope) touchesChat() bool {
	return s.all || s.meta || s.allChats || len(s.chatJIDs) > 0
}
func (s *writeScope) touchesMessages() bool {
	return s.all || s.meta || s.allMessages || s.globalSearch || len(s.msgJIDs) > 0
}

func (s *writeScope) addChatJID(jid string) {
	if s.all || s.meta || s.allChats || jid == "" {
		return
	}
	if s.chatJIDs == nil {
		s.chatJIDs = make(map[string]struct{}, 4)
	}
	s.chatJIDs[jid] = struct{}{}
}

func (s *writeScope) addMsgJID(jid string) {
	if s.all || s.meta || s.allMessages || jid == "" {
		return
	}
	if s.msgJIDs == nil {
		s.msgJIDs = make(map[string]struct{}, 4)
	}
	s.msgJIDs[jid] = struct{}{}
}

type cacheEpoch struct {
	inStoreWrite atomic.Int32
	extGen       atomic.Uint64
	extCooldown  atomic.Int64

	// Per-domain even/odd sequence counters. Odd means a commit affecting this
	// domain is currently in flight; even means idle.
	metaGen    atomic.Uint64
	expiryGen  atomic.Uint64
	chatsGen   atomic.Uint64
	chatGen    atomic.Uint64
	msgGen     atomic.Uint64
	displayGen atomic.Uint64
}

func (e *cacheEpoch) onExternalCommit() {
	if e.inStoreWrite.Load() == 0 {
		e.extGen.Add(1)
		e.extCooldown.Store(time.Now().UnixNano() + int64(50*time.Millisecond))
	}
}

func (e *cacheEpoch) inCooldown() bool {
	until := e.extCooldown.Load()
	if until == 0 {
		return false
	}
	if time.Now().UnixNano() < until {
		return true
	}
	e.extCooldown.CompareAndSwap(until, 0)
	return false
}

func (e *cacheEpoch) beginCommit(scope *writeScope) {
	e.inStoreWrite.Add(1)
	if scope.touchesMeta() {
		e.metaGen.Add(1)
	}
	if scope.touchesExpiry() {
		e.expiryGen.Add(1)
	}
	if scope.touchesChatsList() {
		e.chatsGen.Add(1)
	}
	if scope.touchesChat() {
		e.chatGen.Add(1)
	}
	if scope.touchesMessages() {
		e.msgGen.Add(1)
	}
	if scope.all {
		e.displayGen.Add(1)
	}
}

func (e *cacheEpoch) endCommit(scope *writeScope) {
	if scope.touchesMeta() {
		e.metaGen.Add(1)
	}
	if scope.touchesExpiry() {
		e.expiryGen.Add(1)
	}
	if scope.touchesChatsList() {
		e.chatsGen.Add(1)
	}
	if scope.touchesChat() {
		e.chatGen.Add(1)
	}
	if scope.touchesMessages() {
		e.msgGen.Add(1)
	}
	if scope.all {
		e.displayGen.Add(1)
	}
	e.inStoreWrite.Add(-1)
}

func (e *cacheEpoch) readDisplayToken() (dispGen, ext uint64, usable bool) {
	if e.inCooldown() {
		return 0, 0, false
	}
	dispGen = e.displayGen.Load()
	if dispGen&1 != 0 {
		return 0, 0, false
	}
	ext = e.extGen.Load()
	return dispGen, ext, true
}

func (e *cacheEpoch) validDisplay(dispGen, ext uint64) bool {
	return e.displayGen.Load() == dispGen && e.extGen.Load() == ext && !e.inCooldown()
}

func (e *cacheEpoch) readExpiryToken() (expGen, ext uint64, usable bool) {
	if e.inCooldown() {
		return 0, 0, false
	}
	expGen = e.expiryGen.Load()
	if expGen&1 != 0 {
		return 0, 0, false
	}
	ext = e.extGen.Load()
	return expGen, ext, true
}

func (e *cacheEpoch) validExpiry(expGen, ext uint64) bool {
	return e.expiryGen.Load() == expGen && e.extGen.Load() == ext && !e.inCooldown()
}

func (e *cacheEpoch) readMetaToken() (metaGen, ext uint64, usable bool) {
	if e.inCooldown() {
		return 0, 0, false
	}
	metaGen = e.metaGen.Load()
	if metaGen&1 != 0 {
		return 0, 0, false
	}
	ext = e.extGen.Load()
	return metaGen, ext, true
}

func (e *cacheEpoch) validMeta(metaGen, ext uint64) bool {
	return e.metaGen.Load() == metaGen && e.extGen.Load() == ext && !e.inCooldown()
}

func (e *cacheEpoch) readChatsToken() (chatsGen, expGen, ext uint64, usable bool) {
	if e.inCooldown() {
		return 0, 0, 0, false
	}
	chatsGen = e.chatsGen.Load()
	expGen = e.expiryGen.Load()
	if (chatsGen|expGen)&1 != 0 {
		return 0, 0, 0, false
	}
	ext = e.extGen.Load()
	return chatsGen, expGen, ext, true
}

func (e *cacheEpoch) validChats(chatsGen, expGen, ext uint64) bool {
	return e.chatsGen.Load() == chatsGen && e.expiryGen.Load() == expGen && e.extGen.Load() == ext && !e.inCooldown()
}

func (e *cacheEpoch) readChatToken() (chatGen, metaGen, expGen, ext uint64, usable bool) {
	if e.inCooldown() {
		return 0, 0, 0, 0, false
	}
	chatGen = e.chatGen.Load()
	metaGen = e.metaGen.Load()
	expGen = e.expiryGen.Load()
	if (chatGen|metaGen|expGen)&1 != 0 {
		return 0, 0, 0, 0, false
	}
	ext = e.extGen.Load()
	return chatGen, metaGen, expGen, ext, true
}

func (e *cacheEpoch) validChat(chatGen, metaGen, expGen, ext uint64) bool {
	return e.chatGen.Load() == chatGen && e.metaGen.Load() == metaGen &&
		e.expiryGen.Load() == expGen && e.extGen.Load() == ext && !e.inCooldown()
}

func (e *cacheEpoch) readMessagesToken() (msgGen, metaGen, expGen, ext uint64, usable bool) {
	if e.inCooldown() {
		return 0, 0, 0, 0, false
	}
	msgGen = e.msgGen.Load()
	metaGen = e.metaGen.Load()
	expGen = e.expiryGen.Load()
	if (msgGen|metaGen|expGen)&1 != 0 {
		return 0, 0, 0, 0, false
	}
	ext = e.extGen.Load()
	return msgGen, metaGen, expGen, ext, true
}

func (e *cacheEpoch) validMessages(msgGen, metaGen, expGen, ext uint64) bool {
	return e.msgGen.Load() == msgGen && e.metaGen.Load() == metaGen &&
		e.expiryGen.Load() == expGen && e.extGen.Load() == ext && !e.inCooldown()
}

// genMap is a 2-generation bounded map that rotates cur -> prev on capacity
// rather than dropping every warm entry at once.
type genMap[K comparable, V any] struct {
	cur  map[K]V
	prev map[K]V
	cap  int
}

func (g *genMap[K, V]) get(k K) (V, bool) {
	if g.cur != nil {
		if v, ok := g.cur[k]; ok {
			return v, true
		}
	}
	if g.prev != nil {
		if v, ok := g.prev[k]; ok {
			return v, true
		}
	}
	var zero V
	return zero, false
}

func (g *genMap[K, V]) put(k K, v V) {
	if g.cur == nil {
		g.cur = make(map[K]V, min(g.cap, 16))
	} else if _, exists := g.cur[k]; !exists && len(g.cur) >= g.cap {
		g.prev = g.cur
		g.cur = make(map[K]V, min(g.cap, 16))
	}
	g.cur[k] = v
	if g.prev != nil {
		delete(g.prev, k)
	}
}

func (g *genMap[K, V]) del(k K) {
	if g.cur != nil {
		delete(g.cur, k)
	}
	if g.prev != nil {
		delete(g.prev, k)
	}
}

func (g *genMap[K, V]) deleteFunc(pred func(K) bool) {
	for k := range g.cur {
		if pred(k) {
			delete(g.cur, k)
		}
	}
	for k := range g.prev {
		if pred(k) {
			delete(g.prev, k)
		}
	}
}

func (g *genMap[K, V]) clear() {
	g.cur = nil
	g.prev = nil
}

type chatMeta struct {
	savedNames map[string]string
	aliases    map[string]string
	locked     map[string]bool
}

func (m *chatMeta) canonical(id string) string {
	if m != nil && len(m.aliases) > 0 {
		if target, ok := m.aliases[id]; ok {
			return target
		}
	}
	return id
}

type chatEntry struct {
	chat model.Chat
	err  error
}

type storeCache struct {
	epoch     *cacheEpoch
	populated atomic.Bool

	mu         sync.RWMutex
	extGen     uint64
	hasDisplay bool
	display    model.Display
	hasExpiry  bool
	nextExpiry int64
	meta       *chatMeta
	chats      genMap[model.ChatQuery, model.Chats]
	chat       genMap[string, chatEntry]
	messages   genMap[model.MessageQuery, model.Messages]
}

func newStoreCache(epoch *cacheEpoch) *storeCache {
	return &storeCache{
		epoch:    epoch,
		chats:    genMap[model.ChatQuery, model.Chats]{cap: maxCachedChats / 2},
		chat:     genMap[string, chatEntry]{cap: maxCachedChat / 2},
		messages: genMap[model.MessageQuery, model.Messages]{cap: maxCachedMessages / 2},
	}
}

func (c *storeCache) wipe() {
	c.mu.Lock()
	c.resetLocked(c.epoch.extGen.Load())
	c.mu.Unlock()
}

func (c *storeCache) resetLocked(ext uint64) {
	c.extGen = ext
	c.hasDisplay = false
	c.display = model.Display{}
	c.hasExpiry = false
	c.nextExpiry = 0
	c.meta = nil
	c.chats.clear()
	c.chat.clear()
	c.messages.clear()
	c.populated.Store(false)
}

func (c *storeCache) ensureExtLocked(ext uint64) {
	if c.extGen != ext {
		c.resetLocked(ext)
	}
}

func (c *storeCache) invalidate(scope *writeScope) {
	if scope.isEmpty() || !c.populated.Load() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if scope.all {
		c.resetLocked(c.epoch.extGen.Load())
		return
	}
	if scope.meta {
		c.meta = nil
		c.chats.clear()
		c.chat.clear()
		c.messages.clear()
	} else {
		if scope.chatsList {
			c.chats.clear()
		}
		if scope.allChats {
			c.chat.clear()
		} else if len(scope.chatJIDs) > 0 {
			for jid := range scope.chatJIDs {
				c.chat.del(jid)
			}
		}
		if scope.allMessages {
			c.messages.clear()
		} else if scope.globalSearch || len(scope.msgJIDs) > 0 {
			c.messages.deleteFunc(func(q model.MessageQuery) bool {
				if q.ChatID == "" {
					return scope.globalSearch
				}
				_, hit := scope.msgJIDs[q.ChatID]
				return hit
			})
		}
	}
	if scope.expiry {
		c.hasExpiry = false
		c.nextExpiry = 0
	}
}

func (c *storeCache) getDisplay(dispGen, ext uint64) (model.Display, bool) {
	c.mu.RLock()
	if c.extGen == ext && c.hasDisplay && c.epoch.displayGen.Load() == dispGen && c.epoch.extGen.Load() == ext {
		d := c.display
		c.mu.RUnlock()
		return d, true
	}
	c.mu.RUnlock()
	return model.Display{}, false
}

func (c *storeCache) setDisplay(dispGen, ext uint64, d model.Display) {
	if !c.epoch.validDisplay(dispGen, ext) {
		return
	}
	c.mu.Lock()
	if c.epoch.validDisplay(dispGen, ext) {
		c.ensureExtLocked(ext)
		c.display = d
		c.hasDisplay = true
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) setDisplayOnWrite(d model.Display) {
	ext := c.epoch.extGen.Load()
	c.mu.Lock()
	c.ensureExtLocked(ext)
	c.display = d
	c.hasDisplay = true
	c.populated.Store(true)
	c.mu.Unlock()
}

func (c *storeCache) getNextExpiry(expGen, ext uint64) (int64, bool) {
	c.mu.RLock()
	if c.extGen == ext && c.hasExpiry && c.epoch.expiryGen.Load() == expGen && c.epoch.extGen.Load() == ext {
		exp := c.nextExpiry
		c.mu.RUnlock()
		if exp > 0 && time.Now().Unix() >= exp {
			return 0, false
		}
		return exp, true
	}
	c.mu.RUnlock()
	return 0, false
}

func (c *storeCache) setNextExpiry(expGen, ext uint64, when int64) {
	if !c.epoch.validExpiry(expGen, ext) {
		return
	}
	c.mu.Lock()
	if c.epoch.validExpiry(expGen, ext) {
		c.ensureExtLocked(ext)
		c.nextExpiry = when
		c.hasExpiry = true
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getMeta(metaGen, ext uint64) (*chatMeta, bool) {
	c.mu.RLock()
	if c.extGen == ext && c.meta != nil && c.epoch.metaGen.Load() == metaGen && c.epoch.extGen.Load() == ext {
		m := c.meta
		c.mu.RUnlock()
		return m, true
	}
	c.mu.RUnlock()
	return nil, false
}

func (c *storeCache) setMeta(metaGen, ext uint64, m *chatMeta) {
	if !c.epoch.validMeta(metaGen, ext) {
		return
	}
	c.mu.Lock()
	if c.epoch.validMeta(metaGen, ext) {
		c.ensureExtLocked(ext)
		c.meta = m
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getChats(chatsGen, expGen, ext uint64, q model.ChatQuery) (model.Chats, bool) {
	c.mu.RLock()
	if c.extGen == ext && c.hasExpiry &&
		c.epoch.chatsGen.Load() == chatsGen && c.epoch.expiryGen.Load() == expGen && c.epoch.extGen.Load() == ext {
		exp := c.nextExpiry
		if exp == 0 || time.Now().Unix() < exp {
			if res, ok := c.chats.get(q); ok {
				c.mu.RUnlock()
				return cloneChats(res), true
			}
		}
	}
	c.mu.RUnlock()
	return model.Chats{}, false
}

func (c *storeCache) putChats(chatsGen, expGen, ext uint64, q model.ChatQuery, res model.Chats) {
	if !c.epoch.validChats(chatsGen, expGen, ext) {
		return
	}
	stored := cloneChats(res)
	c.mu.Lock()
	if c.epoch.validChats(chatsGen, expGen, ext) {
		c.ensureExtLocked(ext)
		c.chats.put(q, stored)
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getChat(chatGen, metaGen, expGen, ext uint64, id string) (model.Chat, error, bool) {
	c.mu.RLock()
	if c.extGen == ext && c.hasExpiry && c.meta != nil &&
		c.epoch.chatGen.Load() == chatGen && c.epoch.metaGen.Load() == metaGen &&
		c.epoch.expiryGen.Load() == expGen && c.epoch.extGen.Load() == ext {
		exp := c.nextExpiry
		if exp == 0 || time.Now().Unix() < exp {
			key := c.meta.canonical(id)
			if e, ok := c.chat.get(key); ok {
				c.mu.RUnlock()
				return cloneChat(e.chat), e.err, true
			}
		}
	}
	c.mu.RUnlock()
	return model.Chat{}, nil, false
}

func (c *storeCache) putChat(chatGen, metaGen, expGen, ext uint64, canonID string, chat model.Chat, err error) {
	if !c.epoch.validChat(chatGen, metaGen, expGen, ext) {
		return
	}
	stored := chatEntry{chat: cloneChat(chat), err: err}
	c.mu.Lock()
	if c.epoch.validChat(chatGen, metaGen, expGen, ext) {
		c.ensureExtLocked(ext)
		c.chat.put(canonID, stored)
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getMessages(msgGen, metaGen, expGen, ext uint64, q model.MessageQuery) (model.Messages, bool) {
	c.mu.RLock()
	if c.extGen == ext && c.hasExpiry && c.meta != nil &&
		c.epoch.msgGen.Load() == msgGen && c.epoch.metaGen.Load() == metaGen &&
		c.epoch.expiryGen.Load() == expGen && c.epoch.extGen.Load() == ext {
		exp := c.nextExpiry
		if exp == 0 || time.Now().Unix() < exp {
			if q.ChatID != "" {
				q.ChatID = c.meta.canonical(q.ChatID)
			}
			if res, ok := c.messages.get(q); ok {
				c.mu.RUnlock()
				return cloneMessages(res), true
			}
		}
	}
	c.mu.RUnlock()
	return model.Messages{}, false
}

func (c *storeCache) putMessages(msgGen, metaGen, expGen, ext uint64, q model.MessageQuery, res model.Messages) {
	if !c.epoch.validMessages(msgGen, metaGen, expGen, ext) {
		return
	}
	stored := cloneMessages(res)
	c.mu.Lock()
	if c.epoch.validMessages(msgGen, metaGen, expGen, ext) {
		c.ensureExtLocked(ext)
		c.messages.put(q, stored)
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func cloneChat(c model.Chat) model.Chat {
	if c.Expiration != nil {
		v := *c.Expiration
		c.Expiration = &v
	}
	return c
}

func cloneChats(in model.Chats) model.Chats {
	items := make([]model.Chat, len(in.Items))
	nExp := 0
	for i := range in.Items {
		if in.Items[i].Expiration != nil {
			nExp++
		}
	}
	var slab []uint32
	if nExp > 0 {
		slab = make([]uint32, 0, nExp)
	}
	for i, c := range in.Items {
		if c.Expiration != nil {
			slab = append(slab, *c.Expiration)
			c.Expiration = &slab[len(slab)-1]
		}
		items[i] = c
	}
	return model.Chats{Items: items, Next: in.Next}
}

func cloneMessages(in model.Messages) model.Messages {
	return model.Messages{Items: slices.Clone(in.Items), Next: in.Next}
}
