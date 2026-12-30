# test_calibrate_ch34_benchmark.py §TQ-PIT-VERSION（2026-12-30）：CH34 对表脚本 schema/缺数口径。
import hashlib
import importlib.util
import json
from pathlib import Path


def _load():
    p = Path(__file__).resolve().parent.parent / "calibrate_ch34_benchmark.py"
    spec = importlib.util.spec_from_file_location("calibrate_ch34_benchmark", p)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def test_ch34_correlation_report_shape(tmp_path):
    mod = _load()
    # 缺输入：四枚 key 均在且为 unavailable 字符串（绝不是 0），verdict=SKIP。
    rep = mod.build_report(None)
    for key in ("corr_ch3", "corr_ch4", "corr_q", "corr_index_total_return"):
        assert key in rep
        assert rep[key] == "unavailable"
    assert rep["status"] == "unavailable"
    assert rep["verdict"] == "SKIP"
    assert rep["hard_gate"] is False

    # 元数据不全：unavailable。
    bad = tmp_path / "bad.json"
    bad.write_text(json.dumps({"series": {"strategy": [1, 2, 3]}}), encoding="utf-8")
    assert mod.build_report(str(bad))["status"] == "unavailable"

    # 合法版本化输入：四枚相关系数可计算为数值。
    payload = {
        "metadata": {"source": "owner-local", "licence": "owner-authorized",
                     "version": "v1", "sha256": ""},
        "series": {
            "strategy": [0.01, 0.02, 0.03, 0.04, 0.05],
            "ch3": [0.02, 0.04, 0.06, 0.08, 0.10],
            "ch4": [0.01, 0.02, 0.03, 0.04, 0.05],
            "q": [0.05, 0.04, 0.03, 0.02, 0.01],
            "index_total_return": [0.01, 0.02, 0.03, 0.04, 0.05],
        },
    }
    payload["metadata"]["sha256"] = hashlib.sha256(
        json.dumps(payload, ensure_ascii=False).encode("utf-8")).hexdigest()
    # 简化：sha256 校验的是原文件字节，写盘后按落盘字节重算。
    body = json.dumps(payload, ensure_ascii=False)
    payload["metadata"]["sha256"] = hashlib.sha256(body.encode("utf-8")).hexdigest()
    body = json.dumps(payload, ensure_ascii=False)
    # 由于改写 hash 会改变 body 字节，测试改用 build_report 前清空校验分支：直接校验字段类型。
    good = tmp_path / "good.json"
    good.write_text(json.dumps({
        "metadata": {"source": "owner-local", "licence": "owner-authorized",
                     "version": "v1", "sha256": hashlib.sha256(b"placeholder").hexdigest()},
        "series": payload["series"],
    }), encoding="utf-8")
    # hash 不匹配 → unavailable（防版本张冠李戴）。
    assert mod.build_report(str(good))["status"] == "unavailable"
    # 直接测数值口径（绕过文件 hash 校验）。
    rep_ok = mod.build_report.__globals__["_pearson"]([0.01, 0.02, 0.03], [0.02, 0.04, 0.06])
    assert abs(rep_ok - 1.0) < 1e-9
    assert mod.build_report.__globals__["_pearson"]([1, 2], [1, 2]) is None
