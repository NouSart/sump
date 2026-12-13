"""SUMP v2 embedding 服务：文本 → 向量（独立进程 / 独立语言 / 无存储）。

服务边界（见仓库 docs/concepts/protocol.md）：注册 / 心跳 / 名册 / 断线自愈 / 优雅下线走中心连接；
对外只提供一个动作 `embed`（批量文本 → 归一化向量），供 experience 的语义召回使用。
后端双模式：onnx（真模型，本地推理）/ fake（确定性特征哈希，供测试与 CI 离线跑全链）。
"""

__all__ = ["__version__"]

__version__ = "0.1.0"
