# Modelsell API 文档索引

## 安装与运维

| 要做的事 | 文档 |
| --- | --- |
| 部署、升级或恢复服务 | [Docker 部署指南](installation/docker-modelsell.md) · [宝塔面板部署](installation/BT.md) · [手动启动与版本回滚](installation/manual-operations.md) |
| 管理系统任务 | [Prometheus 指标与告警](system-tasks/prometheus.md) · [任务图片 Base64 保留策略](system-tasks/image-base64-retention.md) |
| 查看模型调用流向 | [Sankey 流量图使用指南](operations/sankey-quick-start.md) |
| 配置模型价格 | [Seedance 与 GPT 价格配置交接](operations/model-pricing-configuration-2026-11-27.md) |

## 开发与接入

- [开发对接文档](开发对接文档.md) · [身份验证](authentication.md)
- [渠道接入与素材库](channel/README.md) · [智能路由与重试](smart-routing-retry.md)
- [代理商模式](agent-reseller-mode.md) · [企业微信通知](wecom-notifications.md)

## 测试与历史记录

- [测试与审查报告](reports/)收录回归、计费核对和升级验证记录。
- [2026 年 6 月归档](archive/2026-06/)收录 [RC14 功能测试](archive/2026-06/RC14_FEATURES_TEST_GUIDE.md)、[合并状态](archive/2026-06/MERGE_STATUS.md)、[系统任务迁移总结](archive/2026-06/SYSTEM_TASK_COMPLETE.md)和 [Sankey 集成记录](archive/2026-06/SANKEY_INTEGRATION_COMPLETE.md)。
