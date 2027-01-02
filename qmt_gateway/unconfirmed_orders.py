# -*- coding: utf-8 -*-
"""§496 / P1-ORDER-UNCONFIRMED-RESTART：§M-3 未确认委托观察项的跨进程持久化副簿。

改前 Gateway._order_unconfirmed 只是内存字典：网关在「passorder 已受理但柜台 ORDER 表尚未
出现」的窗口重启后，观察项丢失，旧单永挂「已报」，既占买入冻结又占同 signal_id 幂等键。
本字典子类把 sid -> 首次判未确认的 epoch 秒数原子写入 <db>.unconfirmed.json 并在启动时读回；
只接受有限正数且不超过 MAX_AGE_SEC 的条目，坏文件不阻断启动；落盘失败只记日志，
绝不改变下单/收敛判定。
"""
import json
import logging
import math
import os
import time

log = logging.getLogger("gateway")


class UnconfirmedOrders(dict):
    MAX_AGE_SEC = 86400

    def __init__(self, path):
        super().__init__()
        self._path = str(path or "")
        self._load()

    def _load(self):
        # 启动时继承前一天内的未确认委托观察项；坏文件或过期项按空启动，绝不阻断网关。
        if not self._path or not os.path.isfile(self._path):
            return
        try:
            with open(self._path, "r", encoding="utf-8") as fh:
                raw = json.load(fh)
            if not isinstance(raw, dict):
                raise ValueError("not a dict")
            now = time.time()
            for sid, ts in raw.items():
                if not isinstance(sid, str) or not sid:
                    continue
                try:
                    v = float(ts)
                except (TypeError, ValueError):
                    continue
                if math.isfinite(v) and 0 < v and now - v <= self.MAX_AGE_SEC:
                    dict.__setitem__(self, sid, v)
        except Exception as e:
            log.warning("[gateway] §496 未确认单观察项读取失败(按空启动): %s: %s", self._path, e)

    def _flush(self):
        if not self._path:
            return
        try:
            tmp = self._path + ".tmp.%d" % os.getpid()
            with open(tmp, "w", encoding="utf-8") as fh:
                json.dump(dict(self), fh, sort_keys=True)
                fh.write("\n")
            os.replace(tmp, self._path)
        except Exception as e:
            log.warning("[gateway] §496 未确认单观察项落盘失败(不影响下单判定): %s: %s", self._path, e)

    def __setitem__(self, key, value):
        dict.__setitem__(self, key, value)
        self._flush()

    def pop(self, key, *args):
        existed = key in self
        out = dict.pop(self, key, *args)
        if existed:
            self._flush()
        return out
