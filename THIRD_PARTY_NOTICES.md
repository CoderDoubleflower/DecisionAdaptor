# 第三方声明

DecisionAdaptor 的运行时代码只使用 Go 标准库，没有第三方 Go 模块依赖。

## LLM Proxy

- 项目：[zwldarren/llm-proxy](https://github.com/zwldarren/llm-proxy)
- 参考版本：`v0.6.2`
- 参考提交：`38fe37a41a1240ed77adaaded524be7e247b9020`
- 参考文件：`src/llm_proxy/models/decisions_bridge.py`
- 用途：理解 TypeSafe System One 与 OpenAI Decisions 的协议转换方式。
- 本项目用 Go 独立实现所需的 `noul` / `predicate` 转换，并按问题名称严格校验响应。未引入该 Python 项目的网关、依赖或运行环境。
- 以下保留其版权与 MIT 许可声明；本声明也随 Docker 镜像分发。

```text
MIT License

Copyright (c) 2026 zwldarren

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## Go runtime 与标准库

编译后的适配器二进制包含 Go runtime 与标准库代码。以下保留 Go 1.27.5 工具链中的 BSD 3-Clause 许可全文；Docker 镜像与发布的二进制压缩包均随附本声明。

```text
Copyright 2009 The Go Authors.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google LLC nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```

## 其他参考

Sub2API 的源码用于核验请求和响应协议、配置入口及故障处理。本项目没有嵌入它的 13 条审计规则或运行时实现。具体核验链接见 [协议核验](docs/protocol-verification.md)。

Go 编译器、标准库和官方构建镜像分别遵循其原有许可证；OpenAI API 和 TypeSafe API 的名称属于各自提供方，本项目不代表其官方产品。
