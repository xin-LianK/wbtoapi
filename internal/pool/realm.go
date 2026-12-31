// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

// 分池选号域：按 realm（cn/global）过滤选号与可用集合。realm=="" 退化为现状。
package pool

import (
	"log"
	"slices"
	"sort"
	"time"
)

// 到期紧迫度的虚拟实例换算见 urgency.go（urgencySlotsLocked）：旧实现是常数
// expiringVirtualSlots=3，所有快过期号同权；现在按各号自己的「烧得完吗」取整。

// CatalogUIDsForRealm 按目录拉取优先级返回该域全部可用账号：个人号在前（按 UID 排序），
// 企业号在后（按 UID 排序）。域目录要的是个人号视角——企业号的名单因企业而异，由它们各自的
// 目录单独记（upstream.FetchAccountCatalog）；单号失效或失败时调用方可按序轮换下一个候选号。
func (p *Pool) CatalogUIDsForRealm(realm string) []string {
	uids := p.AvailableUIDsForRealm(realm)
	if len(uids) == 0 {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	personal := make([]string, 0, len(uids))
	enterprise := make([]string, 0, len(uids))
	for _, uid := range uids {
		e := p.byUID[uid]
		if e == nil {
			continue
		}
		if !e.a.IsEnterprise() {
			personal = append(personal, uid)
		} else {
			enterprise = append(enterprise, uid)
		}
	}
	return append(personal, enterprise...)
}

// CatalogUIDForRealm 拉该域目录用的首个候选账号：可用账号里按 UID 排序第一个个人号，没有个人号时
// 才用企业号。该域没有可用账号返回 ""。
func (p *Pool) CatalogUIDForRealm(realm string) string {
	uids := p.CatalogUIDsForRealm(realm)
	if len(uids) == 0 {
		return ""
	}
	return uids[0]
}

// EnterpriseUIDs 该域没禁用的企业号（按 UID 排序），供定时刷新企业号各自的目录。
func (p *Pool) EnterpriseUIDs(realm string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var uids []string
	for uid, e := range p.byUID {
		if e.disabled || !e.a.IsEnterprise() || (realm != "" && e.a.Realm() != realm) {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}

// AvailableUIDsForRealm 同 AvailableUIDs，但仅返回 Realm()==realm 的账号。
// realm=="" 退化为 AvailableUIDs（现状语义）。
func (p *Pool) AvailableUIDsForRealm(realm string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	uids := make([]string, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !e.healthy(now) {
			continue
		}
		if p.busy(e, now) {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}

// ServableForModelRealm 返回 realm 内此刻**真正能服务该模型**的账号数。
//
// 与 pick 的候选口径一致（healthyForModel 的 6004/11102 模型级冷却豁免、在途租约、
// 积分保底都计入），但**不含 pick 的全冷却兜底**——跨域回退（issue #135）要的正是
// 「这个域此刻有没有健康号」，兜底把冷却号捞回来的乐观语义会掩盖这一点。
//
// 只读：持 RLock 遍历，不改任何状态。realm=="" 时统计全池（与既有 realm 语义一致）。
func (p *Pool) ServableForModelRealm(model, realm string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	n := 0
	for _, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !e.healthyForModel(now, model) {
			continue
		}
		if p.inFlightFull(e) {
			continue
		}
		if p.floorBlockedForRealmModel(e, model, realm, now) {
			continue
		}
		n++
	}
	return n
}

// WeightedAvailableUIDsForModelRealm 返回带虚拟实例权重的可用账号列表。
//
// 普通账号出现 1 次；到期紧迫的账号按紧迫度出现多次（urgencySlotsLocked，
// 1~maxUrgencySlots，见 urgency.go）。调用方继续按原有序列表哈希，即可让新会话对
// 快过期账号形成温和偏好。重复项按 UID 排序后展开，保证同一账号拓扑下不同进程
// 得到一致列表。
//
// 该方法是现有 AvailableUIDsForModelRealm 的增量入口，不改变旧方法语义，也不
// 修改配置、状态或 Redis schema。prefer_expiring=false 时退化为逐账号一次。
func (p *Pool) WeightedAvailableUIDsForModelRealm(model, realm string, skip map[string]bool) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	return p.weightedUIDsLocked(p.servableEntriesLocked(model, realm, skip, now), now)
}

// CheapestWeightedUIDsForModelRealm 新会话分配用：同 WeightedAvailableUIDsForModelRealm，
// 但先按成本分层只留生效层（实测免费 > 无观测 > 实测收费，含条件探索，见
// effectiveCostTierLocked），与 pick 普通轮换同一口径。model 为空不分层。
// 层定下来后再叠快过期硬分层（pool.expiring_first）：层内有快过期号就只分给它们。
// 已绑定会话的续用校验仍走 WeightedAvailableUIDsForModelRealm（不分层、不收窄），
// 免得免费号或快过期号一出现就把绑在收费号上的会话全部挪走、丢掉上游前缀缓存。
// 取写锁：条件探索会写探索计时器。
func (p *Pool) CheapestWeightedUIDsForModelRealm(model, realm string, skip map[string]bool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	cands := p.servableEntriesLocked(model, realm, skip, now)
	if model != "" && len(cands) > 0 {
		best, explored := p.effectiveCostTierLocked(cands, model, realm, now)
		kept := cands[:0]
		for _, e := range cands {
			if ti, _ := e.costTierOf(model, now); ti == best {
				kept = append(kept, e)
			}
		}
		cands = kept
		if explored {
			log.Printf("[pool] cost explore model=%s realm=%q (新会话) window=%s", model, realm, p.costExploreInterval)
		}
	}
	// 快过期硬分层（expiring_first）：与 pick 同一口径——当前候选层内若存在窗口内、
	// 且额度达到 urgency_min_credits 的快过期账号，新会话只分给这些账号，保证「先分
	// 配快过期的号」。层内仍按紧迫度展开后哈希，多个快过期号之间按各自紧迫度均衡。
	// model 为空（不分成本层）时同样生效。
	if p.expiringFirstEnabled() {
		exp := make([]*entry, 0, len(cands))
		for _, e := range cands {
			if p.urgentNow(e, now) {
				exp = append(exp, e)
			}
		}
		if len(exp) > 0 {
			cands = exp
		}
	}
	return p.weightedUIDsLocked(cands, now)
}

// servableEntriesLocked 在该模型与域上可接请求（servableFor 且在途未满）的账号里优先级最高的那一层，按 UID 排序；
// skip 里的号不算（客户端密钥绑了分组时，组外的号）。会话粘性按它续用和分配，所以绑在低优先级号上的会话，
// 等高优先级的号又能接了，下一次请求就回到高优先级那层。调用方持 p.mu（读锁即可）。
func (p *Pool) servableEntriesLocked(model, realm string, skip map[string]bool, now time.Time) []*entry {
	out := make([]*entry, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if skip[uid] || (realm != "" && e.a.Realm() != realm) {
			continue
		}
		if !p.servableFor(e, now, model) {
			continue
		}
		if p.busy(e, now) {
			continue
		}
		out = append(out, e)
	}
	out = p.topPriorityLocked(out, model, realm, now)
	sort.Slice(out, func(i, j int) bool { return out[i].a.UID < out[j].a.UID })
	return out
}

// InTopTier 号此刻在不在这个请求能用的最高优先级那一层里（同会话粘性的候选，skip 里的号不算）。换号时先回
// 这段对话用过的号，也只回这一层的。
func (p *Pool) InTopTier(uid, model, realm string, skip map[string]bool) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.ContainsFunc(p.servableEntriesLocked(model, realm, skip, time.Now()), func(e *entry) bool { return e.a.UID == uid })
}

// weightedUIDsLocked 把账号展开成带虚拟实例权重的 UID 列表（到期紧迫账号按
// urgencySlotsLocked 重复，见 urgency.go）。调用方持 p.mu。
func (p *Pool) weightedUIDsLocked(es []*entry, now time.Time) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		slots := p.urgencySlotsLocked(e, now)
		for i := 0; i < slots; i++ {
			out = append(out, e.a.UID)
		}
	}
	return out
}

// AvailableUIDsForModelRealm 同 AvailableUIDsForModel，但仅返回 Realm()==realm 的账号
// （6004 模型豁免照常生效）。realm=="" 退化为 AvailableUIDsForModel。
func (p *Pool) AvailableUIDsForModelRealm(model, realm string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	uids := make([]string, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !p.servableFor(e, now, model) {
			continue
		}
		if p.busy(e, now) {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}
