# 接在 LiteLLM、new-api 后面

yaihub 只管公司内部的密钥、额度和成本。要**充值、套餐、对外注册**，就把 LiteLLM 或 new-api 放在前面，yaihub 当它的上游。只给内部用的不需要，直接 [领密钥](../design/17-distribution.md#3-自助密钥)。

## 1. 建密钥

每个用途一把应用密钥，并打开最终用户统计。只用一把的话，用量里只看得到“LiteLLM”，分不出是谁：

```bash
./yaihub key create litellm-prod --project search --end-users plain   # 标识是手机号、邮箱的，写 hash
```

- **两边都能限量。** 前面管每个客户，这里管这个用途一共用多少：加 `--usage-quota month:tokens=1000000000`。
- 前面的机器要能访问网关的 8000 端口，不用能访问控制面和 GPU 节点。

## 2. 填到前面

### LiteLLM

```yaml
# config.yaml
model_list:
  - model_name: qwen                      # 给客户看的名字
    litellm_params:
      model: openai/qwen                  # openai/ 后面写 yaihub 的服务名
      api_base: http://<网关地址>:8000/v1
      api_key: os.environ/YAIHUB_KEY
      allowed_openai_params: [user]       # 不写的话，LiteLLM 会把 user 去掉，也不提示
general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
  forward_client_headers_to_llm_api: true # 把 x- 开头的请求头带过来，包括最终用户和请求编号
```

### new-api

在“渠道”里新建一个：

| 填什么 | 值 |
|---|---|
| 类型 | OpenAI |
| API 地址 | `http://<网关地址>:8000`，**不带** `/v1` |
| 密钥 | 上面建的那把 |
| 模型 | yaihub 的服务名 |
| 请求头覆盖 | `{"X-Yaihub-End-User": "{client_header:X-Yaihub-End-User}"}` |

## 3. 分得出最终用户

LiteLLM 和 new-api **不会自己告诉 yaihub 是哪个客户**，要由调用方在请求里写，两种写法选一种：

| 写法 | LiteLLM | new-api |
|---|---|---|
| 请求体的 `user` | 要写上面的 `allowed_openai_params` | 会带过来 |
| 请求头 `X-Yaihub-End-User` | 要打开上面的 `forward_client_headers_to_llm_api` | 要填上面的“请求头覆盖” |

用 OpenAI 的 SDK，加一个参数就行：

```python
client.chat.completions.create(model="qwen", messages=messages, user="customer-42")
```

- new-api 默认去掉 `safety_identifier`，所以别用它，用 `user`。
- 怕调用方忘了写，LiteLLM 可以打开 `general_settings.enforce_user_param: true`，不写就报错。
- 然后在 yaihub 的“用量”里选“最终用户”。请求里没写的合成一行。

## 4. 出错时

| 前面看到 | 意思 |
|---|---|
| 401 | 密钥吊销或过期了。new-api 打开了自动禁用渠道时会把渠道停掉，换好密钥后要手动启用 |
| 429，`insufficient_quota` | 这把密钥或项目的额度用完了，换客户、重试都没用 |
| 503，`overloaded` | 副本忙不过来，过几秒再试 |

LiteLLM 打开 `forward_client_headers_to_llm_api` 后，调用方带来的 `X-Request-Id` 两边是同一个，可以拿它在“请求记录”里查。其余见 [排查失败](troubleshoot.md#请求)。

## 测过什么

LiteLLM v1.115.1 和 new-api v1.0.0-rc.53，用 OpenAI 官方 SDK 走了对话、流式、工具调用、向量，每个请求都分得出最终用户，见 [兼容测试](../../test/compat/README.md)。
