package main

import (
	"fmt"
	"time"
)

func (s *SESSION) IsSegmentStupid(item *segmentChanItem, doLock bool) (crazy bool) {
	if doLock {
		item.mux.RLock()
		defer item.mux.RUnlock()
	}
	// no mutex here! should be locked from caller before or race cond here!
	// Dead: no provider is left to download it from, and every provider is
	// known to lack it or is ignored for downloads. The lists overlap (a bad
	// CRC or a 451 puts a provider in missingOn and ignoreDlOn), so count
	// providers, not list lengths: the sum of the lengths counted such a
	// provider twice, and a part that another provider still had was given up.
	// check me bug? NoDownload-flag !
	for pid := range item.availableOn {
		if !item.ignoreDlOn[pid] {
			return false // a source is left
		}
	}
	for pid := range s.providerList {
		if !item.missingOn[pid] && !item.ignoreDlOn[pid] {
			return false // not known there yet
		}
	}
	return true
}

func (s *SESSION) GoCheckRoutine(wid int, provider *Provider, item *segmentChanItem, sharedCC chan *ConnItem) (code int, err error) {
	if cfg.opt.SloMoC > 0 {
		dlog(cfg.opt.BUG, "GoCheckRoutine SloMoC=%d", cfg.opt.SloMoC)
		time.Sleep(time.Duration(cfg.opt.SloMoC) * time.Millisecond)
	}
	GCounter.Incr("GoCheckRoutines")
	defer GCounter.Decr("GoCheckRoutines")
	if provider.isDown() {
		return 0, fmt.Errorf("GoCheckRoutine '%s' is down: %w", provider.Name, errNoConn) // checkItem marks it failed here
	}

	dlog(cfg.opt.DebugCR, "GoWorker (%d) checking seg.Id='%s' @ '%s' remainingInChan=%d/%d", wid, item.segment.ID, provider.Name, len(s.segmentChansCheck[provider.Group]), cap(s.segmentChansCheck[provider.Group]))

	if cacheON && !cfg.opt.CheckCacheOnBoot {
		cache.CheckCache(item)
	}
	var connitem *ConnItem
	if sharedCC != nil {
		connitem, err = SharedConnGet(sharedCC, provider)
	} else {
		connitem, err = provider.ConnPool.GetConn()
	}
	if err != nil {
		return 0, fmt.Errorf("error in GoCheckRoutine: ConnGet '%s' connitem='%v' sharedCC='%v': %w: %v", provider.Name, connitem, sharedCC, errNoConn, err)
	}
	if connitem == nil || connitem.conn == nil {
		return 0, fmt.Errorf("error in GoCheckRoutine: ConnGet got nil item or conn '%s' connitem='%v'  sharedCC='%v' err='%v'", provider.Name, connitem, sharedCC, err)
	}

	code, msg, err := CMD_STAT(connitem, item)
	if err != nil {
		// connection problem, closed? Or a reply that says nothing about the article (400, 503, ...):
		// code 0, so checkItem tries again on a new conn and never records it as missing
		if code == 0 {
			item.FlagError(provider.id)
		}
		provider.ConnPool.CloseConn(connitem, sharedCC) // close conn on error
		dlog(always, "WARN checking seg.Id='%s' failed @ '%s' code=%d msg='%s' err='%v'", item.segment.ID, provider.Name, code, msg, err)
		return 0, err
	}

	item.mux.Lock() // LOCK item for switch
	switch code {
	case 223:
		// messageid found at provider
		for pid, prov := range s.providerList {
			if prov.Group != provider.Group {
				continue
			}
			item.checkedOn++
			item.availableOn[pid] = true
			delete(item.missingOn, pid)
			if provider.NoDownload {
				item.ignoreDlOn[pid] = true
			}
			if provider.NoUpload {
				item.ignoreUlOn[pid] = true
			}
		}
		//checkedAt += item.checkedAt // segmentBar
		provider.mux.Lock() // mutex #939d articles.checked/available++
		provider.articles.checked++
		provider.articles.available++
		provider.mux.Unlock() // mutex #939d articles.checked/available++

		if cfg.opt.Csv {
			s.fileStatLock.Lock()
			s.fileStat[s.nzbName].available[provider.Name]++
			s.fileStatLock.Unlock()
		}

	default:
		// messageid NOT found at provider
		for id, prov := range s.providerList {
			if prov.Group != provider.Group {
				continue
			}
			item.checkedOn++
			switch code {
			case 430:
				// 430: no download on this provider
				item.missingOn[id] = true
				err = nil // reset error
			case 451:
				// 451: DMCA on this provider: no source, and without another one the item is dead
				item.dmcaOn[id] = true
				item.ignoreDlOn[id] = true
				err = nil // reset error
			}
		}

		// update provider statistics
		provider.mux.Lock() // mutex #3b99 articles.checked/missing++
		provider.articles.checked++
		provider.articles.missing++
		provider.mux.Unlock() // mutex #3b99 articles.checked/missing++
		if cfg.opt.Csv {
			s.fileStatLock.Lock()
			s.fileStat[s.nzbName].missing[provider.Name]++
			s.fileStatLock.Unlock()
		}

	} // end switch
	item.mux.Unlock()

	dlog(cfg.opt.DebugCR, "GoWorker (%d) CheckRoutine end seg.Id='%s' '%s'", wid, item.segment.ID, provider.Name)
	if sharedCC != nil {
		SharedConnReturn(sharedCC, connitem, provider)
	} else {
		provider.ConnPool.ParkConn(wid, connitem, "GoCheckRoutine")
	}
	if testing {
		go func(item *segmentChanItem) {
			s.WorkDividerChan <- &WrappedItem{wItem: item, src: "CR"} // send connitem to work divider
		}(item)
	}

	dlog(cfg.opt.DebugCR, "GoCheckRoutine CMD_STAT seg.Id='%s' code=223 err='%v' @ '%s'", item.segment.ID, err, provider.Name)

	return code, err
} // end func GoCheckRoutine

func (s *SESSION) GoDownsRoutine(wid int, provider *Provider, item *segmentChanItem, sharedCC chan *ConnItem) (int, error) {
	if cfg.opt.SloMoD > 0 {
		dlog(cfg.opt.BUG, "GoDownsRoutine SloMoD=%d", cfg.opt.SloMoD)
		time.Sleep(time.Duration(cfg.opt.SloMoD) * time.Millisecond)
	}
	GCounter.Incr("GoDownsRoutines")
	defer GCounter.Decr("GoDownsRoutines")

	// check cache before download
	if cacheON {
		if cache.ReadCache(item) > 0 {
			dlog(cfg.opt.DebugDR, "GoDownsRoutine: cache hit seg.Id='%s' @ '%s'#'%s'", item.segment.ID, provider.Name, provider.Group)
			s.retireAfterDownload(item) // read only for -yencout: no upload returns its mem slot
			return 920, nil
		}
		if s.IsSegmentStupid(item, true) {
			// no provider has it, it was only queued for the cache, and that copy is damaged or gone
			item.mux.Lock()
			item.flaginDL = false
			item.mux.Unlock()
			return 430, nil
		}
	}

	if provider.isDown() {
		item.FlagError(provider.id) // clears flaginDL, drops availableOn there
		item.mux.Lock()
		item.ignoreDlOn[provider.id] = true
		item.mux.Unlock()
		return 0, fmt.Errorf("GoDownsRoutine '%s' is down: %w", provider.Name, errNoConn)
	}

	start := time.Now() // start time for this routine

	var err error
	var connitem *ConnItem
	if sharedCC != nil {
		connitem, err = SharedConnGet(sharedCC, provider)
	} else {
		connitem, err = provider.ConnPool.GetConn()
	}
	if err != nil {
		item.FlagError(provider.id) // clears flaginDL: the divider would count it as in download forever
		return 0, fmt.Errorf("error in GoDownsRoutine: ConnGet '%s' connitem='%v' sharedCC='%v': %w: %v", provider.Name, connitem, sharedCC, errNoConn, err)
	}
	if connitem == nil || connitem.conn == nil {
		item.FlagError(provider.id)
		return 0, fmt.Errorf("error in GoDownsRoutine: ConnGet got nil item or conn '%s' connitem='%v'  sharedCC='%v': %w", provider.Name, connitem, sharedCC, errNoConn)
	}
	dlog(cfg.opt.DebugWorker, "GoDownsRoutine got connitem='%v' sharedCC='%v' --> CMD_ARTICLE seg.Id='%s'", connitem, sharedCC, item.segment.ID)

	startArticle := time.Now()
	code, msg, rxb, err := CMD(connitem, item, cmdARTICLE)
	if err != nil {
		// connection problem, closed?
		item.FlagError(provider.id)
		provider.ConnPool.CloseConn(connitem, sharedCC) // close conn on error
		dlog(always, "ERROR in GoDownsRoutine: CMD_ARTICLE seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
		return 0, fmt.Errorf("error in GoDownsRoutine: CMD_ARTICLE seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
	}

	dlog(cfg.opt.Debug, "GoDownsRoutine CMD_ARTICLE seg.Id='%s' code=%d msg='%s' err='%v' took=(%d ms)", item.segment.ID, code, msg, err, time.Since(startArticle).Milliseconds())

	switch code {
	case 220:
		dlog(cfg.opt.Debug, "GoDownsRoutine CMD_ARTICLE case 220: seg.Id='%s' code=220 msg='%s' err='%v'", item.segment.ID, msg, err)
		//DecreaseDLQueueCnt() // on code 220 // DISBALED
		if item.size == 0 {
			// readDotLines reports an empty article as damaged: only a safeguard
			item.FlagError(provider.id)
			provider.ConnPool.CloseConn(connitem, sharedCC)
			return 0, fmt.Errorf("error in GoDownsRoutine: CMD_ARTICLE seg.Id='%s' @ '%s'#'%s' code=220 but item.size=0! msg='%s'", item.segment.ID, provider.Name, provider.Group, msg)
		}
		// to calulate total download speed of this session working on a nzb
		s.counter.Add("TMP_RXbytes", uint64(item.size))
		s.counter.Add("TOTAL_RXbytes", uint64(item.size))

		// to calulate total download speed of this provider
		provider.ConnPool.Counter.Add("TMP_RXbytes", uint64(item.size))
		provider.ConnPool.Counter.Add("TOTAL_RXbytes", uint64(item.size))

		// to calulate global total download speed
		GCounter.Add("TMP_RXbytes", uint64(item.size))
		GCounter.Add("TOTAL_RXbytes", uint64(item.size))
		// got the article, set our group to availableOn
	flagProviderdl:
		for pid, prov := range s.providerList {
			if prov.Group != provider.Group {
				// not our group
				continue flagProviderdl
			}
			item.mux.Lock() // mutex #0a11
			item.availableOn[pid] = true
			delete(item.missingOn, pid)
			item.mux.Unlock() // mutex #0a11
		}
		item.mux.Lock() // mutex #e96b
		item.rxb += rxb
		item.flagisDL = true
		item.flaginDL = false
		item.flaginDLMEM = false
		if cfg.opt.ByPassSTAT {
			item.checkedOn++
		}
		item.PrintItemFlags(cfg.opt.DebugFlags, false, "post-CMD_ARTICLE: case 220")
		item.mux.Unlock() // mutex #e96b

		// update statistics
		provider.mux.Lock() // mutex #918f articles.available++/downloaded++
		if cfg.opt.ByPassSTAT {
			provider.articles.available++
			if cfg.opt.Csv {
				s.fileStatLock.Lock()
				s.fileStat[s.nzbName].available[provider.Name]++
				s.fileStatLock.Unlock()
			}
		}
		provider.articles.downloaded++
		provider.mux.Unlock() // mutex #918f articles.available++/downloaded++

		// pass item to cache.
		dlog(cfg.opt.DebugWorker, "DEBUG GoDownsRoutine CMD_ARTICLE: reached cache.Add2Cache seg.Id='%s' @ '%s'#'%s'", item.segment.ID, provider.Name, provider.Group)

		cache.Add2Cache(item)
		// pass to ParkConn

	default:
		dlog(cfg.opt.Debug, "GoDownsRoutine CMD_ARTICLE: case default: seg.Id='%s' code=%d msg='%s' err='%v' '%s'#'%s'", item.segment.ID, code, msg, err, provider.Name, provider.Group)
		// downloading article failed from provider-group
	setFlags:
		for pid, prov := range s.providerList {
			if prov.Group != provider.Group {
				// not our group
				continue setFlags
			}
			// modify availableON and missingON lists in our group
			item.mux.Lock() // mutex #821d

			switch code {
			case 430:
				item.missingOn[pid] = true
			case 451:
				item.dmcaOn[pid] = true
				item.ignoreDlOn[pid] = true
				item.missingOn[pid] = true
			case 99932:
				// got bad_crc
				item.ignoreDlOn[pid] = true
				item.missingOn[pid] = true
				item.errorOn[pid] = true
				delete(item.availableOn, pid)
				dlog(always, "CRC32 failed seg.Id='%s' @ '%s'#'%s'", item.segment.ID, provider.Name, provider.Group)
			default:
				item.ignoreDlOn[pid] = true
			} // end switch code

			// remove provider from availableON list
			delete(item.availableOn, pid)
			item.mux.Unlock() // mutex #821d
		}

		item.mux.Lock() // mutex #030b
		//isdead := len(item.availableOn) == 0 && len(item.missingOn) == len(s.providerList) // check me bug? NoDownload-flag !
		isdead := s.IsSegmentStupid(item, false)
		item.flaginDL = false
		item.mux.Unlock() // mutex #030b

		provider.mux.Lock() // mutex #24b0 articles.available--/missing++
		if provider.articles.available > 0 {
			provider.articles.available--
		}
		provider.articles.missing++
		provider.mux.Unlock() // mutex #24b0 articles.available--/missing++
		if cfg.opt.Csv {
			s.fileStatLock.Lock()
			s.fileStat[s.nzbName].missing[provider.Name]++
			s.fileStatLock.Unlock()
		}

		dlog((code == 430 && cfg.opt.Print430), "INFO DownsRoutine code=430 msg='%s' seg.Id='%s' seg.N=%d isdead=%t availableOn=%d ignoreDlOn=%d missingOn=%d pl=%d", msg, item.segment.ID, item.segment.Number, isdead, len(item.availableOn), len(item.ignoreDlOn), len(item.missingOn), len(s.providerList))

	} // end switch code

	// parkconn
	if sharedCC != nil {
		SharedConnReturn(sharedCC, connitem, provider)
	} else {
		provider.ConnPool.ParkConn(wid, connitem, "GoDownsRoutine")
	}
	if testing {
		go func(item *segmentChanItem) {
			s.WorkDividerChan <- &WrappedItem{wItem: item, src: "DR"} // send connitem to work divider
		}(item)
	}
	dlog(cfg.opt.DebugDR || cfg.opt.DebugWorker, "GoDownsRoutine end seg.Id='%s' @ '%s' took=(%d ms) err='%v'", item.segment.ID, provider.Name, time.Since(start).Milliseconds(), err)
	return code, err
} // end func GoDownsRoutine

func (s *SESSION) GoReupsRoutine(wid int, provider *Provider, item *segmentChanItem, sharedCC chan *ConnItem) (int, error) {
	if cfg.opt.SloMoU > 0 {
		dlog(cfg.opt.BUG, "GoReupsRoutine SloMoU=%d", cfg.opt.SloMoU)
		time.Sleep(time.Duration(cfg.opt.SloMoU) * time.Millisecond)
	}
	GCounter.Incr("GoReupsRoutines")
	defer GCounter.Decr("GoReupsRoutines")
	if provider.isDown() {
		// no upload there this session; the divider retires the item if it has no other target
		item.mux.Lock()
		item.errorOn[provider.id] = true
		item.flaginUP = false
		item.mux.Unlock()
		return 0, fmt.Errorf("GoReupsRoutine '%s' is down: %w", provider.Name, errNoConn)
	}
	//who := fmt.Sprintf("UR=%d@'%s' seg.Id='%s'", wid, provider.Name, item.segment.ID)  // DISABLED MEMRETURN

	item.mux.Lock()
	memlocked := item.memlocked > 0
	item.mux.Unlock()

	if !memlocked {
		dlog(cfg.opt.DebugWorker, "GoReupsRoutine: item not memlocked seg.Id='%s' @ '%s'#'%s'", item.segment.ID, provider.Name, provider.Group)
		if !memlim.MemLockWait(item, "GoUR", s.stopChan) { // gets memlock here
			return 0, fmt.Errorf("error in GoReupsRoutine: waiting for a mem slot seg.Id='%s' @ '%s': %w", item.segment.ID, provider.Name, errSessionStopped)
		}
	}

	var err error
	var connitem *ConnItem
	if sharedCC != nil {
		connitem, err = SharedConnGet(sharedCC, provider)
	} else {
		connitem, err = provider.ConnPool.GetConn()
	}
	if err != nil {
		item.FlagError(provider.id) // clears flaginUP: the divider would count it as in upload forever
		return 0, fmt.Errorf("error in GoReupsRoutine: ConnGet '%s' connitem='%v' sharedCC='%v': %w: %v", provider.Name, connitem, sharedCC, errNoConn, err)
	}
	if connitem == nil || connitem.conn == nil || connitem.srvtp == nil {
		item.FlagError(provider.id)
		return 0, fmt.Errorf("error in GoReupsRoutine: ConnGet got nil item or conn '%s' connitem='%v'  sharedCC='%v': %w", provider.Name, connitem, sharedCC, errNoConn)
	}

	var uploaded, unwanted, retry bool
	var cmd uint8

	//provider.mux.RLock() // FIXME TODO #b8bd287b:
	if provider.PreferIHAVE && provider.capabilities.ihave {
		cmd = 2
	} else if provider.capabilities.post {
		cmd = 1
	} else if provider.capabilities.ihave {
		cmd = 2
	} else {
		// connection problem, closed?
		item.FlagError(provider.id)
		provider.ConnPool.CloseConn(connitem, sharedCC) // close conn on error
		return 0, fmt.Errorf("selecting upload mode failed '%s' caps='%#v'", provider.Name, provider.capabilities)
	}
	//provider.mux.RUnlock() // FIXME TODO #b8bd287b:

	dlog(cfg.opt.DebugUR || cfg.opt.DebugWorker, "ReUp: init seg.Id='%s' @ '%s'#'%s' cmd='%d' (UR=%d)", item.segment.ID, provider.Name, provider.Group, cmd, wid)

	var code int
	var msg string
	var txb uint64  // tx bytes
	freemem := true // flag to free or not to clear memory after upload

	switch cmd {
	case 1:
		code, msg, txb, err = CMD_POST(connitem, item)
		if code == 0 && err != nil {
			// connection problem, closed?
			item.FlagError(provider.id)
			provider.ConnPool.CloseConn(connitem, sharedCC)
			return 0, fmt.Errorf("error in GoReupsRoutine: CMD_POST seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
		}
		switch code {
		case 240:
			uploaded = true
		case 440, 441:
			// refused with a complete reply: the conn stays usable
			dlog(always, "GoReupsRoutine: CMD_POST refused seg.Id='%s' @ '%s'#'%s' code=%d msg='%s'", item.segment.ID, provider.Name, provider.Group, code, msg)
			unwanted = true
		default:
			// The reply (400 idle timeout, 480, 502, ...) does not judge the article:
			// keep it, the error path below closes the conn and schedules a retry.
			dlog(always, "ERROR in GoReupsRoutine: CMD_POST seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
			err = fmt.Errorf("error in GoReupsRoutine: CMD_POST seg.Id='%s' @ '%s'#'%s' code=%d msg='%s' err='%v'", item.segment.ID, provider.Name, provider.Group, code, msg, err)
			freemem = false
		}

	case 2:
		code, msg, txb, err = CMD_IHAVE(connitem, item)
		if code == 0 && err != nil {
			// connection problem, closed?
			item.FlagError(provider.id)
			provider.ConnPool.CloseConn(connitem, sharedCC) // close conn on error
			return 0, fmt.Errorf("error in GoReupsRoutine: CMD_IHAVE seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
		}
		switch code {
		case 235:
			uploaded = true
			// pass
		case 436:
			retry = true
			err = nil
			// pass
		case 435, 437:
			unwanted = true
			err = nil
			// pass
		default:
			// does not judge the article, see POST
			dlog(always, "ERROR in GoReupsRoutine: CMD_IHAVE seg.Id='%s' @ '%s'#'%s' code=%d msg='%s' err='%v'", item.segment.ID, provider.Name, provider.Group, code, msg, err)
			err = fmt.Errorf("error in GoReupsRoutine: CMD_IHAVE seg.Id='%s' @ '%s'#'%s' code=%d msg='%s' err='%v'", item.segment.ID, provider.Name, provider.Group, code, msg, err)
			freemem = false
		}
	} // end switch cmd

	if uploaded {

		// to calulate total upload speed of this session working on a nzb
		s.counter.Add("TMP_TXbytes", uint64(item.size))
		s.counter.Add("TOTAL_TXbytes", uint64(item.size))

		// to calulate total upload speed of this provider
		provider.ConnPool.Counter.Add("TMP_TXbytes", uint64(item.size))
		provider.ConnPool.Counter.Add("TOTAL_TXbytes", uint64(item.size))

		// to calulate global total upload speed
		GCounter.Add("TMP_TXbytes", uint64(item.size))
		GCounter.Add("TOTAL_TXbytes", uint64(item.size))
		// react to finished upload
		item.mux.Lock()
		item.txb += txb
		// flag item on our group as available
		for id, prov := range s.providerList {
			if prov.Group != provider.Group {
				// not our group
				continue
			}
			//item.availableOn[id] = true
			item.uploadedTo[id] = true
			delete(item.missingOn, id)
		}
		item.flaginUP = false
		item.flagisUP = true
		item.fails = 0
		item.mux.Unlock()
		// update provider statistics
		provider.mux.Lock() // mutex #87c9 articles.refreshed++
		provider.articles.refreshed++
		provider.mux.Unlock() // mutex #87c9 articles.refreshed++
		//freemem = true // DISABLED
		//GCounter.Decr("upQueueCnt") // DISABLED

	} else if unwanted {

		// item is unwanted at provider, set flag.
		dlog(always, "Flag Unwanted seg.Id='%s' @ '%s'", item.segment.ID, provider.Name)
		moreProvider := false
		item.mux.Lock()
		for pid, prov := range s.providerList {
			if prov.Group != provider.Group {
				// check other groups
				if !prov.NoUpload && (prov.capabilities.post || prov.capabilities.ihave) {
					if item.missingOn[pid] && !item.unwantedOn[pid] && !item.uploadedTo[pid] {
						moreProvider = true
						break // we have at least one more provider to upload to
					}
				}
				continue
			}
			item.unwantedOn[pid] = true // flag as unwanted on this provider-group
		}
		item.flaginUP = false // no more in upload because it was unwanted
		item.mux.Unlock()

		// TODO: need better check if we have other providers
		// with posting capabilities and queue item to one of them
		if moreProvider {
			freemem = false
			//GCounter.Decr("upQueueCnt") // DISABLED
			//GCounter.Decr("TOTAL_upQueueCnt") // DISABLED
		}

	} else if retry {

		dlog(always, "Flag Retry seg.Id='%s' @ '%s'", item.segment.ID, provider.Name)
		freemem = false // the retry needs the article
		item.mux.Lock()
		item.fails++
		item.retryIn = time.Now().Unix() + 15
		for pid, prov := range s.providerList {
			if prov.Group != provider.Group {
				continue
			}
			if item.fails < maxItemFails {
				item.retryOn[pid] = true
			} else {
				item.errorOn[pid] = true // give up there: a server may answer 436 for ever
			}
		}
		item.flaginUP = false
		item.mux.Unlock()
		//GCounter.Decr("upQueueCnt") // DISABLED
		//GCounter.Decr("TOTAL_upQueueCnt") // DISABLED
	}

	if freemem {
		dlog(cfg.opt.DebugUR || cfg.opt.DebugWorker, "GoWorker (%d) ReupsRoutine freemem seg.Id='%s'", wid, item.segment.ID)
		// clears this item content from memory because it got uploaded
		item.mux.Lock()
		item.article = []string{} // DISABLED-NOT
		item.mux.Unlock()
	} else {
		dlog(always, "GoWorker (%d) WARN ReupsRoutine NO freemem seg.Id='%s'", wid, item.segment.ID)
	}

	if err != nil {
		// handle connection problem / closed connection
		item.FlagError(provider.id)
		provider.ConnPool.CloseConn(connitem, sharedCC) // close conn on error
		dlog(always, "ERROR in GoReupsRoutine: seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
		return 0, fmt.Errorf("error in GoReupsRoutine: seg.Id='%s' @ '%s'#'%s' err='%v'", item.segment.ID, provider.Name, provider.Group, err)
	}

	if sharedCC != nil {
		SharedConnReturn(sharedCC, connitem, provider)
	} else {
		provider.ConnPool.ParkConn(wid, connitem, "GoReupsRoutine")
	}

	dlog(cfg.opt.DebugUR || cfg.opt.DebugWorker, "GoWorker (%d) ReupsRoutine end seg.Id='%s' '%s'#'%s' err='%v'", wid, item.segment.ID, provider.Name, provider.Group, err)
	return code, err
} // end func GoReupsRoutine

// StopRoutines ends the session's work: it closes the download and re-upload
// channels (the workers drain what is left and exit) and then the stopChan.
// Called by LaunchSession after GoWorkDivider, the only sender on those channels, has quit.
// Safe to call more than once.
func (s *SESSION) StopRoutines() {
	dlog(cfg.opt.Debug, "StopRoutines: closing work channels sessId=%d", s.sessId)
	s.closeWorkChans()
	s.stop()
	dlog(cfg.opt.Debug, "StopRoutines: released sessId=%d", s.sessId)
} // end func StopRoutines

// stop closes s.stopChan exactly once. A nil stopChan is ignored.
func (s *SESSION) stop() {
	s.stopOnce.Do(func() {
		if s.stopChan != nil {
			close(s.stopChan)
		}
	})
} // end func stop

// stopped reports whether stop() has run.
func (s *SESSION) stopped() bool {
	if s.stopChan == nil {
		return false
	}
	select {
	case <-s.stopChan:
		return true
	default:
		return false
	}
} // end func stopped

// closeWorkChans closes the download and re-upload channel of every provider
// group exactly once. The maps are keyed by group, so groups with several
// providers are closed only once (looping over providers closed them twice).
// The check channels belong to their feeder and are not touched here.
func (s *SESSION) closeWorkChans() {
	s.closeChansOnce.Do(func() {
		for group, ch := range s.segmentChansDowns {
			closeSegmentChannel("downs", group, ch)
		}
		for group, ch := range s.segmentChansReups {
			closeSegmentChannel("reups", group, ch)
		}
	})
} // end func closeWorkChans

// closeSegmentChannel closes a segment channel. Must only be called by the
// channel's owner, once. Items still buffered are not lost: receivers get them
// before they see the close.
func closeSegmentChannel(kind string, group string, ch chan *segmentChanItem) {
	if ch == nil {
		return
	}
	if n := len(ch); n > 0 {
		dlog(always, "closeSegmentChannel: %s channel of group '%s' still holds %d items, workers will drain them", kind, group, n)
	}
	close(ch)
	dlog(cfg.opt.Debug, "closeSegmentChannel: closed %s channel of group '%s'", kind, group)
} // end func closeSegmentChannel
