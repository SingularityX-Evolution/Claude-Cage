import React from "react";
import { useTranslation } from "./interface-language.mjs";

export function AccountEnvironment({ environment }) {
  const tr = useTranslation();
  if (!environment) return null;
  const mode = environment.proxy_mode === "node" ? "Clash"
    : environment.proxy_mode === "dedicated" ? tr("已有手动网络") : tr("跟随环境出口");
  return <small className="account-environment">
    {tr("时区 {0} · 语言 {1} · 代理 {2}", environment.timezone, environment.language, mode)}
  </small>;
}
