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

type cacheEpoch struct {
	gen          atomic.Uint64
	extGen       atomic.Uint64
	inStoreWrite atomic.Int32
	extCooldown  atomic.Int64
}

func (e *cacheEpoch) onExternalCommit() {
	if e.inStoreWrite.Load() == 0 {
		e.extGen.Add(1)
		e.extCooldown.Store(time.Now().UnixNano() + int64(50*time.Millisecond))
	}
}

func (e *cacheEpoch) readToken() (gen, ext uint64, usable bool) {
	gen = e.gen.Load()
	if gen&1 != 0 {
		return 0, 0, false
	}
	ext = e.extGen.Load()
	if until := e.extCooldown.Load(); until != 0 && time.Now().UnixNano() < until {
		return 0, 0, false
	}
	return gen, ext, true
}

func (e *cacheEpoch) validToken(gen, ext uint64) bool {
	if e.gen.Load() != gen || e.extGen.Load() != ext {
		return false
	}
	if until := e.extCooldown.Load(); until != 0 && time.Now().UnixNano() < until {
		return false
	}
	return true
}

type chatMeta struct {
	savedNames map[string]string
	aliases    map[string]string
	locked     map[string]bool
	hasExpiry  bool
	nextExpiry int64
}

type chatEntry struct {
	chat model.Chat
	err  error
}

type storeCache struct {
	epoch     *cacheEpoch
	populated atomic.Bool

	mu       sync.RWMutex
	gen      uint64
	extGen   uint64
	meta     *chatMeta
	chats    map[model.ChatQuery]model.Chats
	chat     map[string]chatEntry
	messages map[model.MessageQuery]model.Messages
}

func newStoreCache(epoch *cacheEpoch) *storeCache {
	return &storeCache{epoch: epoch}
}

func (c *storeCache) wipe() {
	c.mu.Lock()
	c.resetLocked(0, 0)
	c.mu.Unlock()
}

func (c *storeCache) wipeIfPopulated() {
	if c.populated.Load() {
		c.wipe()
	}
}

func (c *storeCache) resetLocked(gen, ext uint64) {
	c.gen = gen
	c.extGen = ext
	c.meta = nil
	c.chats = nil
	c.chat = nil
	c.messages = nil
	c.populated.Store(false)
}

func (c *storeCache) ensureEpochLocked(gen, ext uint64) {
	if c.gen != gen || c.extGen != ext {
		c.resetLocked(gen, ext)
	}
}

func (c *storeCache) getMeta(gen, ext uint64) (*chatMeta, bool) {
	c.mu.RLock()
	if c.gen == gen && c.extGen == ext && c.meta != nil {
		m := c.meta
		c.mu.RUnlock()
		if m.hasExpiry && m.nextExpiry > 0 && time.Now().Unix() >= m.nextExpiry {
			return nil, false
		}
		return m, true
	}
	c.mu.RUnlock()
	return nil, false
}

func (c *storeCache) setMeta(gen, ext uint64, m *chatMeta) {
	if !c.epoch.validToken(gen, ext) {
		return
	}
	c.mu.Lock()
	if c.epoch.validToken(gen, ext) {
		c.ensureEpochLocked(gen, ext)
		c.meta = m
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getNextExpiry(gen, ext uint64) (int64, bool) {
	m, ok := c.getMeta(gen, ext)
	if ok && m.hasExpiry {
		return m.nextExpiry, true
	}
	return 0, false
}

func (c *storeCache) getChats(gen, ext uint64, q model.ChatQuery) (model.Chats, bool) {
	c.mu.RLock()
	if c.gen == gen && c.extGen == ext && c.meta != nil && c.meta.hasExpiry && c.chats != nil {
		exp := c.meta.nextExpiry
		if exp == 0 || time.Now().Unix() < exp {
			if res, ok := c.chats[q]; ok {
				c.mu.RUnlock()
				return cloneChats(res), true
			}
		}
	}
	c.mu.RUnlock()
	return model.Chats{}, false
}

func (c *storeCache) putChats(gen, ext uint64, q model.ChatQuery, res model.Chats) {
	if !c.epoch.validToken(gen, ext) {
		return
	}
	stored := cloneChats(res)
	c.mu.Lock()
	if c.epoch.validToken(gen, ext) {
		c.ensureEpochLocked(gen, ext)
		if c.chats == nil || len(c.chats) >= maxCachedChats {
			c.chats = make(map[model.ChatQuery]model.Chats, 8)
		}
		c.chats[q] = stored
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getChat(gen, ext uint64, id string) (model.Chat, error, bool) {
	c.mu.RLock()
	if c.gen == gen && c.extGen == ext && c.meta != nil && c.meta.hasExpiry && c.chat != nil {
		exp := c.meta.nextExpiry
		if exp == 0 || time.Now().Unix() < exp {
			if e, ok := c.chat[id]; ok {
				c.mu.RUnlock()
				return cloneChat(e.chat), e.err, true
			}
		}
	}
	c.mu.RUnlock()
	return model.Chat{}, nil, false
}

func (c *storeCache) putChat(gen, ext uint64, id string, chat model.Chat, err error) {
	if !c.epoch.validToken(gen, ext) {
		return
	}
	stored := chatEntry{chat: cloneChat(chat), err: err}
	c.mu.Lock()
	if c.epoch.validToken(gen, ext) {
		c.ensureEpochLocked(gen, ext)
		if c.chat == nil || len(c.chat) >= maxCachedChat {
			c.chat = make(map[string]chatEntry, 16)
		}
		c.chat[id] = stored
		c.populated.Store(true)
	}
	c.mu.Unlock()
}

func (c *storeCache) getMessages(gen, ext uint64, q model.MessageQuery) (model.Messages, bool) {
	c.mu.RLock()
	if c.gen == gen && c.extGen == ext && c.meta != nil && c.meta.hasExpiry && c.messages != nil {
		exp := c.meta.nextExpiry
		if exp == 0 || time.Now().Unix() < exp {
			if res, ok := c.messages[q]; ok {
				c.mu.RUnlock()
				return cloneMessages(res), true
			}
		}
	}
	c.mu.RUnlock()
	return model.Messages{}, false
}

func (c *storeCache) putMessages(gen, ext uint64, q model.MessageQuery, res model.Messages) {
	if !c.epoch.validToken(gen, ext) {
		return
	}
	stored := cloneMessages(res)
	c.mu.Lock()
	if c.epoch.validToken(gen, ext) {
		c.ensureEpochLocked(gen, ext)
		if c.messages == nil || len(c.messages) >= maxCachedMessages {
			c.messages = make(map[model.MessageQuery]model.Messages, 8)
		}
		c.messages[q] = stored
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
	for i, c := range in.Items {
		items[i] = cloneChat(c)
	}
	return model.Chats{Items: items, Next: in.Next}
}

func cloneMessages(in model.Messages) model.Messages {
	return model.Messages{Items: slices.Clone(in.Items), Next: in.Next}
}
