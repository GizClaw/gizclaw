#include "gzc.h"
#include "pb_decode.h"
#include "pb_encode.h"

/* <ctype.h> is host-test only: the SDK sources must stay free of it. */
#include <ctype.h>
#include <stddef.h>
#include <stdio.h>
#include <string.h>

_Static_assert(
    sizeof(gzc_peer_event_t) < 10000,
    "Peer Event must retain the Nanopb oneof union layout");
_Static_assert(
    sizeof(((gizclaw_rpc_v1_APIKeyCreateRequest *)0)->display_name) == 81,
    "API key display name must retain its bounded Nanopb capacity");
_Static_assert(
    sizeof(((gizclaw_rpc_v1_APIKeyCreateResponse *)0)->api_key) == 96,
    "API key secret must retain its bounded Nanopb capacity");
_Static_assert(
    sizeof(((gizclaw_rpc_v1_APIKey *)0)->api_key) == 96,
    "listed API key must retain its bounded Nanopb capacity");
_Static_assert(
    sizeof(((gizclaw_rpc_v1_APIKeyListResponse *)0)->items) /
            sizeof(((gizclaw_rpc_v1_APIKeyListResponse *)0)->items[0]) ==
        100,
    "API key list must retain its bounded Nanopb capacity");

struct gzc_rtc_peer {
  int unused;
};

struct gzc_rtc_channel {
  int id;
};

typedef enum {
  FAKE_RESPONSE_PROTO = 0,
  FAKE_RESPONSE_PROTO_CONTINUATION = 1,
  FAKE_RESPONSE_PROTO_OVERSIZED_CONTINUATION = 2,
  FAKE_RESPONSE_BINARY_STREAM = 3,
  FAKE_RESPONSE_PROTO_ERROR = 4,
  FAKE_RESPONSE_SPEECH_TRANSCRIBE = 5,
  FAKE_RESPONSE_SPEECH_SYNTHESIZE = 6,
  FAKE_RESPONSE_SPEECH_EXTRACT = 7,
  FAKE_RESPONSE_SPEED_TEST = 8,
  FAKE_RESPONSE_DEFERRED_PROTO = 9,
  FAKE_RESPONSE_FIRMWARE_METADATA = 10,
  FAKE_RESPONSE_WORKSPACE_LIST = 11
} fake_response_mode_t;

typedef struct {
  int64_t instant_ms;
  int64_t unix_ms;
  int64_t instant_step_ms;
} fake_clock_t;

typedef struct {
  gzc_webrtc_callbacks_t callbacks;
  struct gzc_rtc_peer peer;
  struct gzc_rtc_channel packet_channel;
  struct gzc_rtc_channel service_channels[16];
  struct gzc_rtc_channel edge_channel;
  struct gzc_rtc_channel remote_channels[GZC_RPC_MAX_INBOUND_CHANNELS + 1u];
  gzc_buf_t sent;
  gzc_buf_t outgoing;
  gzc_buf_t native_sent;
  gzc_buf_t opus_sent;
  gzc_rtc_opus_frame_cb opus_callback;
  void *opus_callback_userdata;
  uint8_t pending_opus[32];
  size_t pending_opus_len;
  int opus_register_count;
  int opus_unregister_count;
  int opus_send_count;
  int opus_send_result;
  int opus_register_result;
  const gzc_platform_t *platform;
  fake_clock_t *clock;
  uint64_t buffered_amount;
  uint64_t low_threshold;
  uint64_t threshold_values[8];
  gzc_rtc_channel_t *threshold_channels[8];
  size_t max_send_len;
  size_t threshold_count;
  int send_calls;
  int fail_send_call;
  int would_block_send_call;
  int poll_count;
  int poll_result_once;
  int last_poll_timeout_ms;
  int create_channel_count;
  size_t next_service_channel;
  int next_service_channel_id;
  bool service_channel_in_use[16];
  gzc_rtc_channel_state_t terminal_on_send;
  gzc_client_t *client;
  gzc_rtc_channel_t *last_send_channel;
  bool edge_channel_in_use;
  int peer_close_count;
  int close_count;
  int stale_close_count;
  gzc_rtc_channel_t *last_closed;
  gzc_rtc_channel_t *terminal_channels[32];
  size_t terminal_channel_count;
  int ice_server_count;
  bool offer_started;
  bool drain_on_poll;
  bool emit_low_event;
  fake_response_mode_t response_mode;
  bool speed_request_seen;
  int64_t speed_upload_bytes;
  int64_t speed_ack_up_bytes;
  int64_t speed_ack_down_bytes;
  int64_t speed_download_bytes;
  gzc_rtc_channel_t *speed_response_channel;
  bool speed_upload_eos_seen;
  bool speed_response_eos_sent;
  bool speed_full_duplex_observed;
  bool speed_flood_download;
  bool defer_next_service_open;
  bool close_peer_on_poll;
  gzc_buf_t *remote_sent;
  gzc_rtc_channel_t *close_channel_on_poll;
  gzc_rtc_channel_state_t close_channel_state_on_poll;
} fake_webrtc_t;

typedef struct {
  const gzc_platform_t *platform;
  const char *server_info_body;
  const char *expected_post_url;
  int get_count;
  int post_count;
  bool expect_admission;
} fake_http_t;

typedef struct {
  const gzc_platform_t *platform;
} fake_crypto_t;

typedef enum {
  FAKE_RPC_PROVIDER_SUCCESS = 0,
  FAKE_RPC_PROVIDER_ERROR = 1,
  FAKE_RPC_PROVIDER_NO_RESPONSE = 2
} fake_rpc_provider_mode_t;

typedef struct {
  int call_count;
  int method;
  size_t last_payload_len;
  fake_rpc_provider_mode_t mode;
} fake_rpc_provider_t;

typedef struct {
  fake_rpc_provider_t *provider;
  gizclaw_rpc_v1_ClientTool tool;
} fake_tool_handler_t;

static fake_webrtc_t *global_fake_webrtc;
static bool fail_next_malloc;
static bool fail_next_realloc;

static int send_fake_speed_download(fake_webrtc_t *fake);

static void *test_malloc(void *userdata, size_t size) {
  (void)userdata;
  if (fail_next_malloc) {
    fail_next_malloc = false;
    return NULL;
  }
  const gzc_platform_t *platform = gzc_default_platform();
  return platform->malloc(platform->userdata, size);
}

static void *test_realloc(void *userdata, void *ptr, size_t size) {
  (void)userdata;
  if (fail_next_realloc) {
    fail_next_realloc = false;
    return NULL;
  }
  const gzc_platform_t *platform = gzc_default_platform();
  return platform->realloc(platform->userdata, ptr, size);
}

static int test_rpc_provider(
    void *userdata,
    int method,
    gzc_str_t request_payload,
    gzc_rpc_provider_respond_fn respond,
    void *respond_userdata) {
  fake_rpc_provider_t *provider = (fake_rpc_provider_t *)userdata;
  if (provider == NULL || respond == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  provider->call_count++;
  provider->method = method;
  provider->last_payload_len = request_payload.len;
  if (provider->mode == FAKE_RPC_PROVIDER_NO_RESPONSE) {
    return GZC_OK;
  }
  if (provider->mode == FAKE_RPC_PROVIDER_ERROR) {
    char message[] = "provider denied";
    const gzc_rpc_provider_response_t response = {
        .has_error = true,
        .error_code =
            gizclaw_rpc_v1_StatusCode_STATUS_CODE_PERMISSION_DENIED,
        .error_message = {
            .data = message,
            .len = sizeof(message) - 1u,
        },
    };
    int rc = respond(respond_userdata, &response);
    memset(message, 'x', sizeof(message) - 1u);
    return rc;
  }
  uint8_t response_payload[] = {0x0a, 0x00};
  const gzc_rpc_provider_response_t response = {
      .payload = response_payload,
      .payload_len = sizeof(response_payload),
  };
  int rc = respond(respond_userdata, &response);
  memset(response_payload, 0xff, sizeof(response_payload));
  return rc;
}

static int test_tool_handler(void *userdata, gzc_str_t payload,
                             gzc_rpc_provider_respond_fn respond, void *out) {
  fake_tool_handler_t *handler = (fake_tool_handler_t *)userdata;
  if (handler->tool == gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_DEVICE_FIND) {
    gizclaw_rpc_v1_ClientDeviceFindRequest find = gizclaw_rpc_v1_ClientDeviceFindRequest_init_zero;
    pb_istream_t input = pb_istream_from_buffer((const pb_byte_t *)payload.data, payload.len);
    if (!pb_decode(&input, gizclaw_rpc_v1_ClientDeviceFindRequest_fields, &find) ||
        !find.has_duration_ms || find.duration_ms != 8000) {
      return GZC_ERR_RPC;
    }
  }
  return test_rpc_provider(handler->provider, (int)handler->tool, payload, respond, out);
}

static int64_t test_time_instant_ms(void *userdata) {
  fake_clock_t *clock = (fake_clock_t *)userdata;
  if (clock == NULL) {
    return 0;
  }
  clock->instant_ms += clock->instant_step_ms;
  return clock->instant_ms;
}

static int64_t test_time_unix_ms(void *userdata) {
  fake_clock_t *clock = (fake_clock_t *)userdata;
  return clock == NULL ? 0 : clock->unix_ms;
}

static bool str_eq_cstr(gzc_str_t value, const char *want) {
  size_t want_len = strlen(want);
  return value.len == want_len && strncmp(value.data, want, want_len) == 0;
}

static int fake_peer_create(void *userdata, const gzc_webrtc_callbacks_t *callbacks, gzc_rtc_peer_t **out_peer) {
  fake_webrtc_t *fake = (fake_webrtc_t *)userdata;
  fake->callbacks = *callbacks;
  *out_peer = &fake->peer;
  return GZC_OK;
}

static bool fake_channel_is_terminal(
    const fake_webrtc_t *fake,
    const gzc_rtc_channel_t *channel) {
  for (size_t i = 0; i < fake->terminal_channel_count; i++) {
    if (fake->terminal_channels[i] == channel) {
      return true;
    }
  }
  return false;
}

static void fake_emit_channel_state(
    fake_webrtc_t *fake,
    gzc_rtc_channel_t *channel,
    const gzc_rtc_channel_info_t *info,
    gzc_rtc_channel_state_t state) {
  if (state == GZC_RTC_CHANNEL_OPEN) {
    for (size_t i = 0; i < fake->terminal_channel_count; i++) {
      if (fake->terminal_channels[i] == channel) {
        fake->terminal_channel_count--;
        fake->terminal_channels[i] =
            fake->terminal_channels[fake->terminal_channel_count];
        break;
      }
    }
  } else if ((state == GZC_RTC_CHANNEL_CLOSED ||
              state == GZC_RTC_CHANNEL_ERROR) &&
             !fake_channel_is_terminal(fake, channel) &&
             fake->terminal_channel_count <
                 sizeof(fake->terminal_channels) /
                     sizeof(fake->terminal_channels[0])) {
    fake->terminal_channels[fake->terminal_channel_count++] = channel;
    if (channel == &fake->edge_channel) {
      fake->edge_channel_in_use = false;
    }
    for (size_t i = 0; i < 16u; i++) {
      if (channel == &fake->service_channels[i]) {
        fake->service_channel_in_use[i] = false;
      }
    }
  }
  fake->callbacks.on_channel_state(
      fake->callbacks.userdata, &fake->peer, channel, info, state);
}

static void fake_channel_close(gzc_rtc_channel_t *channel) {
  if (global_fake_webrtc != NULL) {
    if (fake_channel_is_terminal(global_fake_webrtc, channel)) {
      global_fake_webrtc->stale_close_count++;
    }
    global_fake_webrtc->close_count++;
    global_fake_webrtc->last_closed = channel;
    if (channel == &global_fake_webrtc->edge_channel) {
      global_fake_webrtc->edge_channel_in_use = false;
    }
    for (size_t i = 0; i < 16u; i++) {
      if (channel == &global_fake_webrtc->service_channels[i]) {
        global_fake_webrtc->service_channel_in_use[i] = false;
      }
    }
  }
}

static void fake_peer_close(gzc_rtc_peer_t *peer) {
  (void)peer;
  if (global_fake_webrtc != NULL) {
    global_fake_webrtc->peer_close_count++;
  }
}

static int test_peer_set_opus_frame_callback(
    gzc_rtc_peer_t *peer,
    gzc_rtc_opus_frame_cb callback,
    void *callback_userdata) {
  fake_webrtc_t *fake = global_fake_webrtc;
  if (fake == NULL || peer != &fake->peer) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  fake->opus_callback = callback;
  fake->opus_callback_userdata = callback_userdata;
  if (callback == NULL) {
    fake->opus_unregister_count++;
  } else {
    fake->opus_register_count++;
    if (fake->opus_register_result != GZC_OK) {
      return fake->opus_register_result;
    }
  }
  return GZC_OK;
}

static int test_peer_send_opus(
    gzc_rtc_peer_t *peer,
    const uint8_t *opus,
    size_t opus_len) {
  fake_webrtc_t *fake = global_fake_webrtc;
  if (fake == NULL || peer != &fake->peer || opus == NULL || opus_len == 0u) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  if (fake->opus_send_result != GZC_OK) {
    return fake->opus_send_result;
  }
  gzc_buf_reset(&fake->opus_sent);
  int rc = gzc_buf_append(&fake->opus_sent, fake->platform, opus, opus_len);
  if (rc == GZC_OK) {
    fake->opus_send_count++;
  }
  return rc;
}

static int test_peer_create(void *userdata, const gzc_webrtc_callbacks_t *callbacks, gzc_rtc_peer_t **out_peer) {
  fake_webrtc_t *fake = (fake_webrtc_t *)userdata;
  global_fake_webrtc = fake;
  return fake_peer_create(userdata, callbacks, out_peer);
}

static int test_peer_start_offer(gzc_rtc_peer_t *peer) {
  fake_webrtc_t *fake = global_fake_webrtc;
  fake->offer_started = true;
  gzc_str_t offer = gzc_str_from_cstr("v=0\r\nfake-offer\r\n");
  fake->callbacks.on_local_sdp(fake->callbacks.userdata, peer, GZC_RTC_SDP_OFFER, offer);
  return GZC_OK;
}

static int test_peer_add_ice_server(gzc_rtc_peer_t *peer, gzc_str_t url, gzc_str_t username, gzc_str_t credential) {
  fake_webrtc_t *fake = global_fake_webrtc;
  (void)peer;
  if (fake == NULL || fake->offer_started || !str_eq_cstr(url, "turn:edge.example.com:3478?transport=udp") ||
      !str_eq_cstr(username, "edge\"node") || !str_eq_cstr(credential, "sec\\ret")) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  fake->ice_server_count++;
  return GZC_OK;
}

static int test_peer_set_remote_sdp(gzc_rtc_peer_t *peer, gzc_rtc_sdp_type_t type, gzc_str_t sdp) {
  fake_webrtc_t *fake = global_fake_webrtc;
  (void)peer;
  (void)type;
  (void)sdp;
  gzc_rtc_channel_info_t info;
  memset(&info, 0, sizeof(info));
  info.label = gzc_str_from_cstr("giznet/v1/packet");
  info.stream_id = 0;
  info.ordered = false;
  info.reliable = false;
  fake_emit_channel_state(
      fake, &fake->packet_channel, &info, GZC_RTC_CHANNEL_OPEN);
  return GZC_OK;
}

static gzc_rtc_channel_t *allocate_fake_service_channel(fake_webrtc_t *fake) {
  for (size_t offset = 0; offset < 15u; offset++) {
    size_t index = (fake->next_service_channel + offset) % 15u;
    if (!fake->service_channel_in_use[index]) {
      fake->service_channel_in_use[index] = true;
      fake->next_service_channel = (index + 1u) % 15u;
      fake->service_channels[index].id = ++fake->next_service_channel_id;
      return &fake->service_channels[index];
    }
  }
  return NULL;
}

static int test_peer_create_data_channel(gzc_rtc_peer_t *peer, const gzc_rtc_channel_config_t *config, gzc_rtc_channel_t **out_channel) {
  (void)peer;
  fake_webrtc_t *fake = global_fake_webrtc;
  if (config == NULL || config->label.data == NULL || out_channel == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  if (config->label.len == strlen("giznet/v1/packet") &&
      strncmp(config->label.data, "giznet/v1/packet", config->label.len) == 0) {
    if (config->ordered || config->reliable) {
      return GZC_ERR_INVALID_ARGUMENT;
    }
    *out_channel = &fake->packet_channel;
    if (fake->callbacks.on_channel_state != NULL) {
      gzc_rtc_channel_info_t info;
      memset(&info, 0, sizeof(info));
      info.label = gzc_str_from_cstr("giznet/v1/packet");
      info.stream_id = 0;
      info.ordered = false;
      info.reliable = false;
      fake_emit_channel_state(
          fake, &fake->packet_channel, &info, GZC_RTC_CHANNEL_OPEN);
    }
  } else if (config->label.len == strlen("giznet/v1/service/0") &&
             strncmp(config->label.data, "giznet/v1/service/0", config->label.len) == 0) {
    if (!config->ordered || !config->reliable) {
      return GZC_ERR_INVALID_ARGUMENT;
    }
    gzc_rtc_channel_t *channel =
        allocate_fake_service_channel(fake);
    if (channel == NULL) {
      return GZC_ERR_CHANNEL_LIMIT;
    }
    *out_channel = channel;
    if (fake->callbacks.on_channel_state != NULL) {
      gzc_rtc_channel_info_t info;
      memset(&info, 0, sizeof(info));
      info.label = gzc_str_from_cstr("giznet/v1/service/0");
      info.stream_id = 1;
      info.ordered = true;
      info.reliable = true;
      fake_emit_channel_state(fake, channel, &info, GZC_RTC_CHANNEL_OPEN);
    }
  } else if (
      (config->label.len == strlen("giznet/v1/service/49") &&
       strncmp(
           config->label.data,
           "giznet/v1/service/49",
           config->label.len) == 0) ||
      (config->label.len == strlen("giznet/v1/service/48") &&
       strncmp(
           config->label.data,
           "giznet/v1/service/48",
           config->label.len) == 0)) {
    if (!config->ordered || !config->reliable) {
      return GZC_ERR_INVALID_ARGUMENT;
    }
    gzc_rtc_channel_t *channel = NULL;
    if (config->label.data[config->label.len - 1u] == '9' &&
        !fake->edge_channel_in_use) {
      channel = &fake->edge_channel;
      fake->edge_channel_in_use = true;
    } else {
      channel = allocate_fake_service_channel(fake);
    }
    if (channel == NULL) {
      return GZC_ERR_CHANNEL_LIMIT;
    }
    *out_channel = channel;
    if (fake->defer_next_service_open) {
      fake->defer_next_service_open = false;
    } else if (fake->callbacks.on_channel_state != NULL) {
      gzc_rtc_channel_info_t info;
      memset(&info, 0, sizeof(info));
      info.label = config->label;
      info.stream_id =
          config->label.data[config->label.len - 1u] == '9' ? 49u : 48u;
      info.ordered = true;
      info.reliable = true;
      fake_emit_channel_state(fake, channel, &info, GZC_RTC_CHANNEL_OPEN);
    }
  } else if (config->label.len == strlen("giznet/v1/service/32") &&
             strncmp(config->label.data, "giznet/v1/service/32", config->label.len) == 0) {
    if (!config->ordered || !config->reliable) {
      return GZC_ERR_INVALID_ARGUMENT;
    }
    gzc_rtc_channel_t *channel = &fake->service_channels[15];
    if (fake->service_channel_in_use[15]) {
      return GZC_ERR_CHANNEL_LIMIT;
    }
    fake->service_channel_in_use[15] = true;
    *out_channel = channel;
    if (fake->callbacks.on_channel_state != NULL) {
      gzc_rtc_channel_info_t info;
      memset(&info, 0, sizeof(info));
      info.label = gzc_str_from_cstr("giznet/v1/service/32");
      info.stream_id = 32;
      info.ordered = true;
      info.reliable = true;
      fake_emit_channel_state(fake, channel, &info, GZC_RTC_CHANNEL_OPEN);
    }
  } else {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  fake->create_channel_count++;
  return GZC_OK;
}

static int test_peer_poll(gzc_rtc_peer_t *peer, int timeout_ms) {
  (void)peer;
  fake_webrtc_t *fake = global_fake_webrtc;
  fake->poll_count++;
  fake->last_poll_timeout_ms = timeout_ms;
  if (fake->clock != NULL) {
    fake->clock->instant_ms += timeout_ms > 0 ? timeout_ms : 1;
    fake->clock->unix_ms -= 1000;
  }
  if (fake->poll_result_once != GZC_OK) {
    int rc = fake->poll_result_once;
    fake->poll_result_once = GZC_OK;
    return rc;
  }
  if (fake->close_channel_on_poll != NULL) {
    gzc_rtc_channel_t *channel = fake->close_channel_on_poll;
    fake->close_channel_on_poll = NULL;
    fake_emit_channel_state(fake, channel, NULL,
                            fake->close_channel_state_on_poll);
  }
  if (fake->close_peer_on_poll) {
    fake->close_peer_on_poll = false;
    fake->callbacks.on_peer_state(
        fake->callbacks.userdata,
        &fake->peer,
        GZC_RTC_PEER_CLOSED);
  }
  if (fake->pending_opus_len != 0u && fake->opus_callback != NULL) {
    size_t len = fake->pending_opus_len;
    fake->pending_opus_len = 0u;
    fake->opus_callback(
        fake->opus_callback_userdata,
        &fake->peer,
        fake->pending_opus,
        len);
  }
  if (fake->drain_on_poll && fake->buffered_amount > fake->low_threshold) {
    fake->buffered_amount = fake->low_threshold;
    if (fake->emit_low_event && fake->callbacks.on_channel_buffered_amount_low != NULL) {
      fake->callbacks.on_channel_buffered_amount_low(
          fake->callbacks.userdata,
          &fake->peer,
          fake->last_send_channel);
    }
  }
  if (fake->response_mode == FAKE_RESPONSE_SPEED_TEST &&
      fake->speed_request_seen) {
    return send_fake_speed_download(fake);
  }
  return GZC_OK;
}

static int append_test_frame(const gzc_platform_t *platform, gzc_buf_t *out, gzc_rpc_frame_type_t type, const uint8_t *data, size_t len) {
  gzc_rpc_frame_t frame;
  memset(&frame, 0, sizeof(frame));
  frame.type = type;
  frame.data = data;
  frame.len = len;
  return gzc_rpc_frame_encode(platform, &frame, out);
}

static int append_test_varint(const gzc_platform_t *platform, gzc_buf_t *out, uint64_t value) {
  uint8_t buf[10];
  size_t n = 0;
  do {
    uint8_t b = (uint8_t)(value & 0x7fu);
    value >>= 7;
    if (value != 0) {
      b |= 0x80u;
    }
    buf[n++] = b;
  } while (value != 0 && n < sizeof(buf));
  return gzc_buf_append(out, platform, buf, n);
}

static int append_test_key(const gzc_platform_t *platform, gzc_buf_t *out, unsigned field, unsigned wire_type) {
  return append_test_varint(platform, out, ((uint64_t)field << 3) | wire_type);
}

static int append_test_proto_bytes(const gzc_platform_t *platform, gzc_buf_t *out, unsigned field, const uint8_t *data, size_t len) {
  int rc = append_test_key(platform, out, field, 2);
  if (rc != GZC_OK) {
    return rc;
  }
  rc = append_test_varint(platform, out, len);
  if (rc != GZC_OK) {
    return rc;
  }
  return gzc_buf_append(out, platform, data, len);
}

static int append_test_proto_varint(const gzc_platform_t *platform, gzc_buf_t *out, unsigned field, uint64_t value) {
  int rc = append_test_key(platform, out, field, 0);
  if (rc != GZC_OK) {
    return rc;
  }
  return append_test_varint(platform, out, value);
}

static int send_deferred_rpc_response(
    fake_webrtc_t *fake,
    gzc_rtc_channel_t *channel,
    int64_t server_time,
    bool fail_request_allocation) {
  gzc_buf_t result;
  gzc_buf_t response;
  gzc_buf_t framed;
  gzc_buf_init(&result);
  gzc_buf_init(&response);
  gzc_buf_init(&framed);
  int rc = append_test_proto_varint(
      fake->platform, &result, 1, (uint64_t)server_time);
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(
        fake->platform, &response, 1, (const uint8_t *)"1", 1u);
  }
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(
        fake->platform, &response, 2, result.data, result.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(
        fake->platform,
        &framed,
        GZC_RPC_FRAME_BINARY,
        response.data,
        response.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(
        fake->platform, &framed, GZC_RPC_FRAME_EOS, NULL, 0u);
  }
  if (rc == GZC_OK) {
    fail_next_realloc = fail_request_allocation;
    fake->callbacks.on_channel_message(
        fake->callbacks.userdata,
        &fake->peer,
        channel,
        NULL,
        framed.data,
        framed.len,
        false);
    fail_next_realloc = false;
  }
  gzc_buf_free(&result, fake->platform);
  gzc_buf_free(&response, fake->platform);
  gzc_buf_free(&framed, fake->platform);
  return rc;
}

static int encode_test_pb_message(
    const gzc_platform_t *platform,
    const pb_msgdesc_t *fields,
    const void *message,
    gzc_buf_t *out) {
  pb_ostream_t sizing = PB_OSTREAM_SIZING;
  if (!pb_encode(&sizing, fields, message)) {
    return GZC_ERR_RPC;
  }
  uint8_t *buf = (uint8_t *)platform->malloc(platform->userdata, sizing.bytes_written == 0 ? 1 : sizing.bytes_written);
  if (buf == NULL) {
    return GZC_ERR_NO_MEMORY;
  }
  pb_ostream_t stream = pb_ostream_from_buffer(buf, sizing.bytes_written);
  int rc = GZC_OK;
  if (!pb_encode(&stream, fields, message)) {
    rc = GZC_ERR_RPC;
  } else {
    rc = gzc_buf_append(out, platform, buf, sizing.bytes_written);
  }
  platform->free(platform->userdata, buf);
  return rc;
}

static int decode_test_pb_message(gzc_str_t payload, const pb_msgdesc_t *fields, void *message) {
  pb_istream_t stream = pb_istream_from_buffer((const pb_byte_t *)payload.data, payload.len);
  return pb_decode(&stream, fields, message) ? GZC_OK : GZC_ERR_RPC;
}

static const char *const brightness_fields[] = {"brightness_percent"};
static const char *const volume_fields[] = {"volume_percent"};
static const gzc_mhs_capability_t mhs_discovery_expected[] = {
    {"display.main", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_DISPLAY, brightness_fields, 1u},
    {"led.status", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_LED, brightness_fields, 1u},
    {"speaker.main", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_SPEAKER, volume_fields, 1u},
    {"display.aux-2", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_DISPLAY, NULL, 0u},
};

typedef struct {
  const char *const *expected;
  size_t count;
  size_t seen;
} mhs_string_check_t;

static bool check_mhs_string(pb_istream_t *stream, const pb_field_t *field, void **arg) {
  (void)field;
  mhs_string_check_t *check = *arg;
  char actual[64];
  const size_t size = stream->bytes_left;
  return check->seen < check->count && size <= sizeof(actual) &&
         size == strlen(check->expected[check->seen]) &&
         pb_read(stream, (pb_byte_t *)actual, size) &&
         memcmp(actual, check->expected[check->seen++], size) == 0;
}

static bool check_mhs_capability(pb_istream_t *stream, const pb_field_t *field, void **arg) {
  (void)field;
  size_t *seen = *arg;
  if (*seen >= sizeof(mhs_discovery_expected) / sizeof(mhs_discovery_expected[0])) {
    return false;
  }
  const gzc_mhs_capability_t *expected = &mhs_discovery_expected[(*seen)++];
  mhs_string_check_t id = {&expected->id, 1u, 0u};
  mhs_string_check_t fields = {expected->write_fields, expected->write_field_count, 0u};
  gizclaw_rpc_v1_MhsV0InstanceCapability actual =
      gizclaw_rpc_v1_MhsV0InstanceCapability_init_zero;
  actual.id.funcs.decode = check_mhs_string;
  actual.id.arg = &id;
  actual.write_fields.funcs.decode = check_mhs_string;
  actual.write_fields.arg = &fields;
  return pb_decode(stream, gizclaw_rpc_v1_MhsV0InstanceCapability_fields, &actual) &&
         actual.hwd == expected->hwd && id.seen == id.count && fields.seen == fields.count;
}

static bool count_repeated_message(pb_istream_t *stream, const pb_field_t *field, void **arg) {
  (void)field;
  size_t *count = (size_t *)(*arg);
  if (count == NULL) {
    return false;
  }
  (*count)++;
  return pb_read(stream, NULL, stream->bytes_left);
}

static int read_test_varint(const uint8_t *data, size_t len, size_t *offset, uint64_t *out) {
  uint64_t value = 0;
  unsigned shift = 0;
  while (*offset < len && shift <= 63) {
    uint8_t b = data[(*offset)++];
    value |= ((uint64_t)(b & 0x7fu)) << shift;
    if ((b & 0x80u) == 0) {
      *out = value;
      return GZC_OK;
    }
    shift += 7;
  }
  return GZC_ERR_RPC;
}

static int read_test_proto_method_id(gzc_str_t payload, unsigned *out_method_id) {
  size_t offset = 0;
  while (offset < payload.len) {
    uint64_t key = 0;
    int rc = read_test_varint((const uint8_t *)payload.data, payload.len, &offset, &key);
    if (rc != GZC_OK) {
      return rc;
    }
    unsigned field = (unsigned)(key >> 3);
    unsigned wire_type = (unsigned)(key & 0x7u);
    if (field == 2 && wire_type == 0) {
      uint64_t value = 0;
      rc = read_test_varint((const uint8_t *)payload.data, payload.len, &offset, &value);
      if (rc != GZC_OK) {
        return rc;
      }
      *out_method_id = (unsigned)value;
      return GZC_OK;
    }
    if (wire_type == 0) {
      uint64_t ignored = 0;
      rc = read_test_varint((const uint8_t *)payload.data, payload.len, &offset, &ignored);
    } else if (wire_type == 2) {
      uint64_t size = 0;
      rc = read_test_varint((const uint8_t *)payload.data, payload.len, &offset, &size);
      if (rc == GZC_OK && size <= payload.len - offset) {
        offset += (size_t)size;
      } else if (rc == GZC_OK) {
        rc = GZC_ERR_RPC;
      }
    } else {
      rc = GZC_ERR_RPC;
    }
    if (rc != GZC_OK) {
      return rc;
    }
  }
  return GZC_ERR_RPC;
}

static size_t first_frame_size(const gzc_buf_t *bytes) {
  if (bytes == NULL || bytes->len < 4) {
    return 0;
  }
  return 4 + ((size_t)bytes->data[0] | ((size_t)bytes->data[1] << 8));
}

static int send_fake_speed_response_envelope(
    fake_webrtc_t *fake,
    gzc_rtc_channel_t *channel) {
  gzc_buf_t result;
  gzc_buf_t response;
  gzc_buf_t framed;
  gzc_buf_init(&result);
  gzc_buf_init(&response);
  gzc_buf_init(&framed);
  int rc = append_test_proto_varint(
      fake->platform, &result, 1, (uint64_t)fake->speed_ack_down_bytes);
  if (rc == GZC_OK) {
    rc = append_test_proto_varint(
        fake->platform, &result, 2, (uint64_t)fake->speed_ack_up_bytes);
  }
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(
        fake->platform, &response, 1,
        (const uint8_t *)"1", 1u);
  }
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(
        fake->platform, &response, 2, result.data, result.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(
        fake->platform, &framed, GZC_RPC_FRAME_BINARY,
        response.data, response.len);
  }
  if (rc == GZC_OK) {
    fake->callbacks.on_channel_message(
        fake->callbacks.userdata, &fake->peer, channel, NULL,
        framed.data, framed.len, false);
  }
  gzc_buf_free(&result, fake->platform);
  gzc_buf_free(&response, fake->platform);
  gzc_buf_free(&framed, fake->platform);
  return rc;
}

static int send_fake_speed_download(fake_webrtc_t *fake) {
  if (fake == NULL || fake->speed_response_channel == NULL ||
      fake->speed_response_eos_sent) {
    return GZC_OK;
  }
  if (fake->speed_flood_download) {
    static const uint8_t flood[66u * 1024u] = {0};
    fake->speed_flood_download = false;
    fake->callbacks.on_channel_message(
        fake->callbacks.userdata,
        &fake->peer,
        fake->speed_response_channel,
        NULL,
        flood,
        sizeof(flood),
        false);
    return GZC_OK;
  }
  gzc_buf_t framed;
  gzc_buf_init(&framed);
  static const uint8_t payload[32u * 1024u] = {0};
  int rc = GZC_OK;
  for (size_t frame_count = 0;
       rc == GZC_OK && frame_count < 16u &&
       fake->speed_download_bytes < fake->speed_ack_down_bytes;
       frame_count++) {
    gzc_buf_reset(&framed);
    size_t count =
        (size_t)(fake->speed_ack_down_bytes - fake->speed_download_bytes);
    if (count > sizeof(payload)) {
      count = sizeof(payload);
    }
    rc = append_test_frame(
        fake->platform,
        &framed,
        GZC_RPC_FRAME_BINARY,
        payload,
        count);
    if (rc == GZC_OK) {
      fake->speed_download_bytes += (int64_t)count;
      if (!fake->speed_upload_eos_seen &&
          (fake->speed_upload_bytes > 0 || fake->outgoing.len > 0)) {
        fake->speed_full_duplex_observed = true;
      }
    }
    if (rc == GZC_OK) {
      fake->callbacks.on_channel_message(
          fake->callbacks.userdata,
          &fake->peer,
          fake->speed_response_channel,
          NULL,
          framed.data,
          framed.len,
          false);
    }
  }
  gzc_buf_reset(&framed);
  if (rc == GZC_OK &&
      fake->speed_download_bytes >= fake->speed_ack_down_bytes &&
      fake->speed_upload_eos_seen) {
    rc = append_test_frame(
        fake->platform,
        &framed,
        GZC_RPC_FRAME_EOS,
        NULL,
        0);
    if (rc == GZC_OK) {
      fake->speed_response_eos_sent = true;
    }
    if (rc == GZC_OK) {
      fake->callbacks.on_channel_message(
          fake->callbacks.userdata,
          &fake->peer,
          fake->speed_response_channel,
          NULL,
          framed.data,
          framed.len,
          false);
    }
  }
  gzc_buf_free(&framed, fake->platform);
  return rc;
}

static int test_channel_send_frame(gzc_rtc_channel_t *channel, const uint8_t *data, size_t len, bool is_text) {
  fake_webrtc_t *fake = global_fake_webrtc;
  if (channel == &fake->packet_channel && !is_text) {
    gzc_buf_reset(&fake->sent);
    return gzc_buf_append(&fake->sent, fake->platform, data, len);
  }
  for (size_t i = 0; i < GZC_RPC_MAX_INBOUND_CHANNELS + 1u; i++) {
    if (channel == &fake->remote_channels[i] && !is_text) {
      if (fake->remote_sent != NULL) {
        int rc = gzc_buf_append(&fake->remote_sent[i], fake->platform, data, len);
        if (rc != GZC_OK)
          return rc;
      }
      return gzc_buf_append(&fake->sent, fake->platform, data, len);
    }
  }
  if (channel == &fake->service_channels[15] && !is_text) {
    gzc_buf_reset(&fake->sent);
    return gzc_buf_append(
        &fake->sent, fake->platform, data, len);
  }
  bool known_channel = channel == &fake->edge_channel;
  for (size_t i = 0; i < 16 && !known_channel; i++) {
    known_channel = channel == &fake->service_channels[i];
  }
  if (!known_channel || is_text) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  gzc_rtc_channel_t *response_channel = channel;
  gzc_rpc_frame_t request_frame;
  int frame_rc = gzc_rpc_frame_decode(data, len, &request_frame);
  bool is_eos =
      frame_rc == GZC_OK && request_frame.type == GZC_RPC_FRAME_EOS;
  if (fake->response_mode == FAKE_RESPONSE_SPEED_TEST) {
    if (frame_rc != GZC_OK) {
      return frame_rc;
    }
    if (request_frame.type == GZC_RPC_FRAME_BINARY) {
      if (!fake->speed_request_seen) {
        unsigned method_id = 0;
        int rc = read_test_proto_method_id(
            gzc_str_from_parts(
                (const char *)request_frame.data, request_frame.len),
            &method_id);
        if (rc != GZC_OK ||
            method_id !=
                gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN) {
          return GZC_ERR_RPC;
        }
        fake->speed_request_seen = true;
        fake->speed_response_channel = response_channel;
        return send_fake_speed_response_envelope(
            fake,
            response_channel);
      } else {
        fake->speed_upload_bytes += (int64_t)request_frame.len;
      }
      return gzc_buf_append(
          &fake->sent, fake->platform, data, len);
    }
    if (request_frame.type != GZC_RPC_FRAME_EOS ||
        !fake->speed_request_seen ||
        fake->speed_upload_bytes != fake->speed_ack_up_bytes) {
      return GZC_ERR_RPC;
    }
    fake->speed_upload_eos_seen = true;
    return GZC_OK;
  }
  if (fake->response_mode == FAKE_RESPONSE_DEFERRED_PROTO) {
    return GZC_OK;
  }
  if ((fake->response_mode == FAKE_RESPONSE_SPEECH_TRANSCRIBE ||
       fake->response_mode == FAKE_RESPONSE_SPEECH_EXTRACT) &&
      !is_eos) {
    return gzc_buf_append(&fake->sent, fake->platform, data, len);
  }
  if (is_eos && fake->response_mode != FAKE_RESPONSE_SPEECH_TRANSCRIBE &&
      fake->response_mode != FAKE_RESPONSE_SPEECH_EXTRACT) {
    return GZC_OK;
  }
  gzc_buf_reset(&fake->sent);
  int rc = gzc_buf_append(&fake->sent, fake->platform, data, len);
  if (rc != GZC_OK) {
    return rc;
  }
  if (fake->response_mode == FAKE_RESPONSE_BINARY_STREAM ||
      fake->response_mode == FAKE_RESPONSE_SPEECH_SYNTHESIZE) {
    const char *response_id = "1";
    const uint8_t first[] = {0x01, 0x02};
    const uint8_t second[] = {0x03};
    gzc_buf_t response_result;
    gzc_buf_t response_payload;
    gzc_buf_t framed;
    gzc_buf_init(&response_result);
    gzc_buf_init(&response_payload);
    gzc_buf_init(&framed);
    if (fake->response_mode == FAKE_RESPONSE_SPEECH_SYNTHESIZE) {
      rc = append_test_proto_bytes(
          fake->platform,
          &response_result,
          1,
          (const uint8_t *)"audio/pcm",
          strlen("audio/pcm"));
    } else {
      rc = append_test_proto_varint(fake->platform, &response_result, 1, 3);
    }
    if (rc == GZC_OK && fake->response_mode == FAKE_RESPONSE_BINARY_STREAM) {
      rc = append_test_proto_varint(fake->platform, &response_result, 2, 0);
    }
    if (rc == GZC_OK) {
      rc = append_test_proto_bytes(fake->platform, &response_payload, 1, (const uint8_t *)response_id, strlen(response_id));
    }
    if (rc == GZC_OK) {
      rc = append_test_proto_bytes(fake->platform, &response_payload, 2, response_result.data, response_result.len);
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_BINARY, response_payload.data, response_payload.len);
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_BINARY, first, sizeof(first));
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_BINARY, second, sizeof(second));
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_EOS, NULL, 0);
    }
    if (rc == GZC_OK) {
      fake->callbacks.on_channel_message(
          fake->callbacks.userdata,
          &fake->peer,
          response_channel,
          NULL,
          framed.data,
          framed.len,
          false);
    }
    gzc_buf_free(&response_result, fake->platform);
    gzc_buf_free(&response_payload, fake->platform);
    gzc_buf_free(&framed, fake->platform);
    return rc;
  }
  if (fake->response_mode == FAKE_RESPONSE_PROTO_OVERSIZED_CONTINUATION) {
    gzc_buf_t framed;
    gzc_buf_init(&framed);
    uint8_t *chunk = (uint8_t *)fake->platform->malloc(fake->platform->userdata, GZC_RPC_MAX_FRAME_SIZE);
    if (chunk == NULL) {
      return GZC_ERR_NO_MEMORY;
    }
    memset(chunk, 0, GZC_RPC_MAX_FRAME_SIZE);
    for (size_t i = 0; i < 17 && rc == GZC_OK; i++) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_TEXT, chunk, GZC_RPC_MAX_FRAME_SIZE);
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_EOS, NULL, 0);
    }
    if (rc == GZC_OK) {
      fake->callbacks.on_channel_message(
          fake->callbacks.userdata,
          &fake->peer,
          response_channel,
          NULL,
          framed.data,
          framed.len,
          false);
    }
    fake->platform->free(fake->platform->userdata, chunk);
    gzc_buf_free(&framed, fake->platform);
    return rc;
  }
  const char *response_id = "1";
  gzc_buf_t response_result;
  gzc_buf_t response_error;
  gzc_buf_t response_payload;
  gzc_buf_t framed;
  gzc_buf_init(&response_result);
  gzc_buf_init(&response_error);
  gzc_buf_init(&response_payload);
  gzc_buf_init(&framed);
  if (fake->response_mode == FAKE_RESPONSE_PROTO_ERROR) {
    rc = append_test_proto_varint(fake->platform, &response_error, 1, 7);
    if (rc == GZC_OK) {
      rc = append_test_proto_bytes(fake->platform, &response_error, 2, (const uint8_t *)"denied", strlen("denied"));
    }
  } else if (fake->response_mode == FAKE_RESPONSE_SPEECH_TRANSCRIBE) {
    rc = append_test_proto_bytes(
        fake->platform,
        &response_result,
        1,
        (const uint8_t *)"hello",
        strlen("hello"));
  } else if (fake->response_mode == FAKE_RESPONSE_SPEECH_EXTRACT) {
    rc = append_test_proto_bytes(
        fake->platform,
        &response_result,
        1,
        (const uint8_t *)"name is GizClaw",
        strlen("name is GizClaw"));
    if (rc == GZC_OK) {
      rc = append_test_proto_bytes(
          fake->platform,
          &response_result,
          2,
          (const uint8_t *)"{\"name\":\"GizClaw\"}",
          strlen("{\"name\":\"GizClaw\"}"));
    }
  } else if (fake->response_mode == FAKE_RESPONSE_FIRMWARE_METADATA) {
    rc = append_test_proto_bytes(fake->platform, &response_result, 1, (const uint8_t *)"modem", 5);
    if (rc == GZC_OK) {
      rc = append_test_proto_bytes(fake->platform, &response_result, 2, (const uint8_t *)"null", 4);
    }
  } else if (fake->response_mode == FAKE_RESPONSE_WORKSPACE_LIST) {
    /* An empty, terminal Workspace page is valid for every selector state. */
    rc = append_test_proto_bytes(fake->platform, &response_result, 4, (const uint8_t *)"profile", 7);
    if (rc == GZC_OK) {
      rc = append_test_proto_bytes(fake->platform, &response_result, 5, (const uint8_t *)"revision", 8);
    }
  } else {
    rc = append_test_proto_varint(fake->platform, &response_result, 1, 99);
  }
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(fake->platform, &response_payload, 1, (const uint8_t *)response_id, strlen(response_id));
  }
  if (rc == GZC_OK && fake->response_mode == FAKE_RESPONSE_PROTO_ERROR) {
    rc = append_test_proto_bytes(fake->platform, &response_payload, 3, response_error.data, response_error.len);
  }
  if (rc == GZC_OK) {
    if (fake->response_mode != FAKE_RESPONSE_PROTO_ERROR) {
      rc = append_test_proto_bytes(fake->platform, &response_payload, 2, response_result.data, response_result.len);
    }
  }
  if (rc == GZC_OK && fake->response_mode == FAKE_RESPONSE_PROTO_CONTINUATION) {
    size_t split = response_payload.len / 2;
    rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_TEXT, response_payload.data, split);
    if (rc == GZC_OK) {
      rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_TEXT, response_payload.data + split, response_payload.len - split);
    }
  } else if (rc == GZC_OK) {
    rc = append_test_frame(fake->platform, &framed, GZC_RPC_FRAME_BINARY, response_payload.data, response_payload.len);
  }
  if (rc != GZC_OK) {
    gzc_buf_free(&response_result, fake->platform);
    gzc_buf_free(&response_error, fake->platform);
    gzc_buf_free(&response_payload, fake->platform);
    return rc;
  }
  gzc_rpc_frame_t eos_frame;
  memset(&eos_frame, 0, sizeof(eos_frame));
  eos_frame.type = GZC_RPC_FRAME_EOS;
  rc = gzc_rpc_frame_encode(fake->platform, &eos_frame, &framed);
  if (rc != GZC_OK) {
    gzc_buf_free(&response_result, fake->platform);
    gzc_buf_free(&response_error, fake->platform);
    gzc_buf_free(&response_payload, fake->platform);
    gzc_buf_free(&framed, fake->platform);
    return rc;
  }
  fake->callbacks.on_channel_message(
      fake->callbacks.userdata,
      &fake->peer,
      response_channel,
      NULL,
      framed.data,
      framed.len,
      false);
  gzc_buf_free(&response_result, fake->platform);
  gzc_buf_free(&response_error, fake->platform);
  gzc_buf_free(&response_payload, fake->platform);
  gzc_buf_free(&framed, fake->platform);
  return GZC_OK;
}

static void consume_test_bytes(gzc_buf_t *bytes, size_t len) {
  if (len >= bytes->len) {
    bytes->len = 0;
    if (bytes->data != NULL) {
      bytes->data[0] = 0;
    }
    return;
  }
  memmove(bytes->data, bytes->data + len, bytes->len - len);
  bytes->len -= len;
  bytes->data[bytes->len] = 0;
}

static int test_channel_send(gzc_rtc_channel_t *channel, const uint8_t *data, size_t len, bool is_text) {
  fake_webrtc_t *fake = global_fake_webrtc;
  if (fake == NULL || (data == NULL && len != 0)) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  fake->send_calls++;
  if (fake->fail_send_call == fake->send_calls) {
    return GZC_ERR_WEBRTC;
  }
  if (fake->would_block_send_call == fake->send_calls) {
    return GZC_ERR_WOULD_BLOCK;
  }
  if (len > fake->max_send_len) {
    fake->max_send_len = len;
  }
  fake->buffered_amount += len;
  bool service_channel = channel == &fake->edge_channel;
  for (size_t i = 0; i < 16 && !service_channel; i++) {
    service_channel = channel == &fake->service_channels[i];
  }
  if (!service_channel || is_text) {
    return test_channel_send_frame(channel, data, len, is_text);
  }
  fake->last_send_channel = channel;
  int rc = gzc_buf_append(&fake->native_sent, fake->platform, data, len);
  if (rc != GZC_OK) {
    return rc;
  }
  rc = gzc_buf_append(&fake->outgoing, fake->platform, data, len);
  while (rc == GZC_OK) {
    size_t frame_size = first_frame_size(&fake->outgoing);
    if (frame_size < 4 || fake->outgoing.len < frame_size) {
      break;
    }
    gzc_buf_t frame;
    gzc_buf_init(&frame);
    rc = gzc_buf_append(&frame, fake->platform, fake->outgoing.data, frame_size);
    consume_test_bytes(&fake->outgoing, frame_size);
    if (rc == GZC_OK) {
      rc = test_channel_send_frame(channel, frame.data, frame.len, false);
    }
    gzc_buf_free(&frame, fake->platform);
  }
  return rc;
}

static int test_channel_buffered_amount(gzc_rtc_channel_t *channel, uint64_t *out_bytes) {
  (void)channel;
  if (global_fake_webrtc == NULL || out_bytes == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  *out_bytes = global_fake_webrtc->buffered_amount;
  return GZC_OK;
}

static int test_channel_set_buffered_amount_low_threshold(
    gzc_rtc_channel_t *channel,
    uint64_t bytes) {
  (void)channel;
  if (global_fake_webrtc == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  fake_webrtc_t *fake = global_fake_webrtc;
  fake->low_threshold = bytes;
  if (fake->threshold_count < sizeof(fake->threshold_values) / sizeof(fake->threshold_values[0])) {
    fake->threshold_values[fake->threshold_count] = bytes;
    fake->threshold_channels[fake->threshold_count] = channel;
    fake->threshold_count++;
  }
  return GZC_OK;
}

static void announce_remote_rpc(fake_webrtc_t *fake, size_t index) {
  gzc_rtc_channel_info_t info;
  memset(&info, 0, sizeof(info));
  info.label = gzc_str_from_cstr("giznet/v1/service/0");
  info.stream_id = (uint16_t)(3 + index);
  info.ordered = true;
  info.reliable = true;
  fake->remote_channels[index].id = (int)(3 + index);
  fake->callbacks.on_remote_channel(
      fake->callbacks.userdata, &fake->peer, &fake->remote_channels[index], &info);
  fake_emit_channel_state(
      fake, &fake->remote_channels[index], &info, GZC_RTC_CHANNEL_OPEN);
}

static void close_remote_rpc_with_state(
    fake_webrtc_t *fake,
    size_t index,
    gzc_rtc_channel_state_t state) {
  gzc_rtc_channel_info_t info;
  memset(&info, 0, sizeof(info));
  info.label = gzc_str_from_cstr("giznet/v1/service/0");
  info.stream_id = (uint16_t)(3 + index);
  info.ordered = true;
  info.reliable = true;
  fake_emit_channel_state(
      fake, &fake->remote_channels[index], &info, state);
}

static void close_remote_rpc(fake_webrtc_t *fake, size_t index) {
  close_remote_rpc_with_state(
      fake, index, GZC_RTC_CHANNEL_CLOSED);
}

typedef struct {
  size_t envelope_count;
  size_t frame_count;
  size_t binary_bytes;
  size_t eos_count;
} stream_count_t;

typedef struct {
  int code;
  size_t frame_count;
  size_t eos_count;
  bool has_error;
  bool message_ok;
} stream_error_t;

static int count_stream_frame(void *userdata, const gzc_rpc_frame_t *frame) {
  stream_count_t *count = (stream_count_t *)userdata;
  if (count == NULL || frame == NULL) {
    return GZC_ERR_RPC;
  }
  if (frame->type == GZC_RPC_FRAME_EOS) {
    if (frame->len != 0u) {
      return GZC_ERR_RPC;
    }
    count->eos_count++;
    return GZC_OK;
  }
  if (frame->type != GZC_RPC_FRAME_BINARY) {
    return GZC_ERR_RPC;
  }
  if (count->envelope_count == 0) {
    count->envelope_count++;
    return GZC_OK;
  }
  count->frame_count++;
  count->binary_bytes += frame->len;
  return GZC_OK;
}

static int block_stream_frame(void *userdata, const gzc_rpc_frame_t *frame) {
  (void)userdata;
  (void)frame;
  return GZC_ERR_WOULD_BLOCK;
}

static uint64_t test_rpc_service(gizclaw_rpc_v1_RpcMethod method) {
  return method == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_PEER_LOOKUP ||
                 method ==
                     gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_PEER_ASSIGN ||
                 method ==
                     gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_ROUTE_RESOLVE ||
                 method ==
                     gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_API_KEY_RESOLVE
             ? 0x31u
             : 0u;
}

static gzc_rpc_request_t *test_last_rpc_request;

static int test_rpc_call(gzc_client_t *client,
                         gizclaw_rpc_v1_RpcMethod method,
                         gzc_str_t params,
                         gzc_rpc_response_t *out_response) {
  gzc_rpc_request_destroy(test_last_rpc_request);
  test_last_rpc_request = NULL;
  gzc_rpc_request_t *request = NULL;
  int rc = gzc_rpc_request_start(client, test_rpc_service(method), method,
                                 params, 5000, NULL, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, out_response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  test_last_rpc_request = request;
  return rc;
}

static int test_rpc_call_stream(gzc_client_t *client,
                                gizclaw_rpc_v1_RpcMethod method,
                                gzc_str_t params,
                                gzc_rpc_frame_cb on_frame,
                                void *userdata) {
  gzc_rpc_request_t *request = NULL;
  int rc = gzc_rpc_request_start_stream(
      client, test_rpc_service(method), method, params, 5000, on_frame,
      userdata, NULL, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_finish_write(request)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  gzc_rpc_response_t response;
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, &response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  gzc_rpc_request_destroy(request);
  return rc;
}

static int capture_stream_error_frame(void *userdata, const gzc_rpc_frame_t *frame) {
  stream_error_t *captured = (stream_error_t *)userdata;
  if (captured == NULL || frame == NULL) {
    return GZC_ERR_RPC;
  }
  if (frame->type == GZC_RPC_FRAME_EOS) {
    if (frame->len != 0u) {
      return GZC_ERR_RPC;
    }
    captured->eos_count++;
    return GZC_OK;
  }
  if (frame->type != GZC_RPC_FRAME_BINARY) {
    return GZC_ERR_RPC;
  }
  gzc_rpc_response_t response;
  int rc = gzc_rpc_decode_response_envelope(gzc_str_from_parts((const char *)frame->data, frame->len), &response);
  if (rc != GZC_OK) {
    return rc;
  }
  captured->frame_count++;
  captured->has_error = response.has_error;
  captured->code = response.error.code;
  captured->message_ok = str_eq_cstr(response.error.message, "denied");
  return GZC_OK;
}

typedef struct {
  gzc_rpc_request_t *request;
  int status;
  int result_status;
  bool result_id_ok;
} complete_record_t;

typedef struct {
  complete_record_t records[8];
  size_t count;
  size_t overflow;
} complete_log_t;

/*
 * Records one terminal notification and proves the final result is already
 * readable from inside the completion callback.
 */
static void record_request_complete(
    void *userdata,
    gzc_rpc_request_t *request,
    int status) {
  complete_log_t *log = (complete_log_t *)userdata;
  if (log == NULL) {
    return;
  }
  if (log->count >= sizeof(log->records) / sizeof(log->records[0])) {
    log->overflow++;
    return;
  }
  complete_record_t *record = &log->records[log->count++];
  record->request = request;
  record->status = status;
  gzc_rpc_response_t response;
  memset(&response, 0, sizeof(response));
  record->result_status = gzc_rpc_request_result(request, &response);
  record->result_id_ok =
      record->result_status == GZC_OK && str_eq_cstr(response.id, "1");
}

typedef enum {
  RPC_EVENT_RESPONSE = 1,
  RPC_EVENT_DATA = 2,
  RPC_EVENT_EOS = 3,
  RPC_EVENT_COMPLETE = 4
} rpc_event_t;

typedef struct {
  rpc_event_t events[12];
  size_t count;
  size_t overflow;
  bool saw_response;
  complete_log_t complete;
} stream_order_t;

static void stream_order_push(stream_order_t *order, rpc_event_t event) {
  if (order->count >= sizeof(order->events) / sizeof(order->events[0])) {
    order->overflow++;
    return;
  }
  order->events[order->count++] = event;
}

static int stream_order_frame(void *userdata, const gzc_rpc_frame_t *frame) {
  stream_order_t *order = (stream_order_t *)userdata;
  if (order == NULL || frame == NULL) {
    return GZC_ERR_RPC;
  }
  if (frame->type == GZC_RPC_FRAME_EOS) {
    if (frame->len != 0u) {
      return GZC_ERR_RPC;
    }
    stream_order_push(order, RPC_EVENT_EOS);
    return GZC_OK;
  }
  if (frame->type != GZC_RPC_FRAME_BINARY) {
    return GZC_ERR_RPC;
  }
  stream_order_push(
      order, order->saw_response ? RPC_EVENT_DATA : RPC_EVENT_RESPONSE);
  order->saw_response = true;
  return GZC_OK;
}

static void stream_order_complete(
    void *userdata,
    gzc_rpc_request_t *request,
    int status) {
  stream_order_t *order = (stream_order_t *)userdata;
  if (order == NULL) {
    return;
  }
  stream_order_push(order, RPC_EVENT_COMPLETE);
  record_request_complete(&order->complete, request, status);
}

static bool complete_log_reports(
    const complete_log_t *log,
    const gzc_rpc_request_t *request,
    int status) {
  return log->count == 1u && log->overflow == 0u &&
         log->records[0].request == request &&
         log->records[0].status == status &&
         log->records[0].result_status == status;
}

static int expect(bool ok, const char *message);

static int test_http_request(void *userdata, const gzc_http_request_t *request, gzc_http_response_t *out_response) {
  fake_http_t *fake = (fake_http_t *)userdata;
  if (request == NULL || out_response == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  out_response->status_code = 200;
  gzc_buf_init(&out_response->body);
  if (request->method == GZC_HTTP_METHOD_GET) {
    fake->get_count++;
    if (!str_eq_cstr(request->url, "http://example.invalid:9820/server-info")) {
      return GZC_ERR_INVALID_ARGUMENT;
    }
    const char *body = fake->server_info_body == NULL
                           ? "{\"protocol\":\"gizclaw-webrtc\",\"public_key\":\"8mfzTdZB1JA43QmNAMWfTfkj5GC9TJxJFveThi9tvK6J\",\"endpoint\":\"ice.invalid:9820\",\"signaling_path\":\"/custom/offer\",\"ice_servers\":[{\"urls\":[\"turn:edge.example.com:3478?transport=udp\"],\"username\":\"edge\\\"node\",\"credential\":\"sec\\\\ret\"}]}"
                           : fake->server_info_body;
    return gzc_buf_append_cstr(&out_response->body, fake->platform, body);
  }
  fake->post_count++;
  if (fake->expect_admission) {
    fake->expect_admission = false;
    const uint8_t prefix[] = {0x47, 0x5a, 0x4f, 0x46, 0x01, 0x00, 0x29, 0x08, 0x01, 0x12, 0x1e, 0x67, 0x69, 0x7a, 0x63, 0x6c, 0x61, 0x77, 0x2e, 0x63, 0x6f, 0x6d, 0x2f, 0x72, 0x65, 0x67, 0x69, 0x73, 0x74, 0x72, 0x61, 0x74, 0x69, 0x6f, 0x6e, 0x5f, 0x74, 0x6f, 0x6b, 0x65, 0x6e, 0x1a, 0x05, 0x74, 0x6f, 0x6b, 0x65, 0x6e};
    if (expect(request->body_len > sizeof(prefix) && memcmp(request->body, prefix, sizeof(prefix)) == 0,
               "connect seals the client-owned credential copy") != 0)
      return GZC_ERR_SIGNALING;
  }
  const char *expected_post_url = fake->expected_post_url == NULL
                                      ? "http://example.invalid:9820/custom/offer"
                                      : fake->expected_post_url;
  if (request->method != GZC_HTTP_METHOD_POST ||
      !str_eq_cstr(request->url, expected_post_url) ||
      request->body == NULL || request->body_len == 0 ||
      request->header_count != GZC_SIGNALING_HEADER_COUNT) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  return gzc_buf_append_cstr(&out_response->body, fake->platform, "v=0\r\nfake-answer\r\n");
}

static void test_http_response_free(void *userdata, gzc_http_response_t *response) {
  fake_http_t *fake = (fake_http_t *)userdata;
  gzc_buf_free(&response->body, fake->platform);
}

static int test_keypair_from_private(void *userdata, const gzc_key_t *private_key, gzc_keypair_t *out_keypair) {
  (void)userdata;
  if (private_key == NULL || out_keypair == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  out_keypair->private_key = *private_key;
  memset(&out_keypair->public_key, 0x22, sizeof(out_keypair->public_key));
  return GZC_OK;
}

static int test_dh(void *userdata, const gzc_keypair_t *local, const gzc_public_key_t *remote, gzc_key_t *out_shared) {
  (void)userdata;
  if (local == NULL || remote == NULL || out_shared == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  memset(out_shared, 0x33, sizeof(*out_shared));
  return GZC_OK;
}

static int test_hkdf_sha256(
    void *userdata,
    const uint8_t *secret,
    size_t secret_len,
    const uint8_t *salt,
    size_t salt_len,
    gzc_str_t info,
    uint8_t *out,
    size_t out_len) {
  (void)userdata;
  (void)secret;
  (void)secret_len;
  (void)salt;
  (void)salt_len;
  (void)info;
  if (out == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  memset(out, 0x44, out_len);
  return GZC_OK;
}

static int test_aead_copy(
    void *userdata,
    gzc_cipher_mode_t mode,
    const uint8_t *key,
    size_t key_len,
    const uint8_t *nonce,
    size_t nonce_len,
    const uint8_t *input,
    size_t input_len,
    const uint8_t *aad,
    size_t aad_len,
    gzc_buf_t *out) {
  fake_crypto_t *fake = (fake_crypto_t *)userdata;
  (void)mode;
  (void)key;
  (void)key_len;
  (void)nonce;
  (void)nonce_len;
  (void)aad;
  (void)aad_len;
  if ((input == NULL && input_len != 0) || out == NULL) {
    return GZC_ERR_INVALID_ARGUMENT;
  }
  return gzc_buf_append(out, fake->platform, input, input_len);
}

static int expect(bool ok, const char *message) {
  if (!ok) {
    fprintf(stderr, "FAIL: %s\n", message);
    return 1;
  }
  return 0;
}

static int hex_nibble(char value) {
  if (value >= '0' && value <= '9') {
    return value - '0';
  }
  if (value >= 'a' && value <= 'f') {
    return value - 'a' + 10;
  }
  return -1;
}

static int test_workspace_list_system_filter(void) {
  for (int state = 0; state < 3; ++state) {
    gizclaw_rpc_v1_WorkspaceListRequest request =
        gizclaw_rpc_v1_WorkspaceListRequest_init_zero;
    request.has_system = state != 0;
    request.system = state == 2;
    uint8_t encoded[8];
    pb_ostream_t output = pb_ostream_from_buffer(encoded, sizeof(encoded));
    if (!pb_encode(&output, gizclaw_rpc_v1_WorkspaceListRequest_fields,
                   &request) ||
        output.bytes_written != (state == 0 ? 0u : 2u) ||
        (state != 0 && (encoded[0] != 0x20 || encoded[1] != request.system))) {
      return 1;
    }
    gizclaw_rpc_v1_WorkspaceListRequest decoded =
        gizclaw_rpc_v1_WorkspaceListRequest_init_zero;
    pb_istream_t input =
        pb_istream_from_buffer(encoded, output.bytes_written);
    if (!pb_decode(&input, gizclaw_rpc_v1_WorkspaceListRequest_fields,
                   &decoded) ||
        decoded.has_system != request.has_system ||
        decoded.system != request.system) {
      return 1;
    }
  }
  return 0;
}

static int test_peer_event_golden_vectors(void) {
  static const char *const vectors[] = {
      "0801100152220a0873747265616d2d611001180220022a0475736572320a617564696f2f6f707573",
      "080110025a4b0a0873747265616d2d611002180320022a09617373697374616e74320a617564696f2f6f7075733a220a1743484154524f4f4d5f4d454d4245525f52454d4f564544120772656d6f766564",
      "08011003621e0a0873747265616d2d62100118022209617373697374616e742a0368656c",
      "080110046a200a0873747265616d2d62100218032209617373697374616e742a0568656c6c6f",
      "0801100572100a0a6469726563742d612d6210021804",
      "080110067a180a06706565722d62120a6469726563742d612d6218022005",
      "080110078201190a0767726f75702d61120a67726f75702d726f6f6d18042006",
  };
  for (size_t i = 0; i < sizeof(vectors) / sizeof(vectors[0]); ++i) {
    const char *hex = vectors[i];
    size_t hex_len = strlen(hex);
    uint8_t expected[128];
    if ((hex_len & 1u) != 0 || hex_len / 2u > sizeof(expected)) {
      return 1;
    }
    size_t expected_len = hex_len / 2u;
    for (size_t j = 0; j < expected_len; ++j) {
      int high = hex_nibble(hex[j * 2u]);
      int low = hex_nibble(hex[j * 2u + 1u]);
      if (high < 0 || low < 0) {
        return 1;
      }
      expected[j] = (uint8_t)((high << 4) | low);
    }
    gzc_peer_event_t event = gizclaw_events_v1_PeerEvent_init_zero;
    pb_istream_t input = pb_istream_from_buffer(expected, expected_len);
    if (!pb_decode(&input, gizclaw_events_v1_PeerEvent_fields, &event)) {
      return 1;
    }
    uint8_t encoded[128];
    pb_ostream_t output = pb_ostream_from_buffer(encoded, sizeof(encoded));
    if (!pb_encode(&output, gizclaw_events_v1_PeerEvent_fields, &event) ||
        output.bytes_written != expected_len ||
        memcmp(encoded, expected, expected_len) != 0) {
      return 1;
    }
  }
  return 0;
}

static int test_json_ascii_classification(void) {
  const char all_ascii_whitespace[] =
      "\t\n\v\f\r {\"value\":0}\t\n\v\f\r ";
  if (expect(
          gzc_json_validate_object(
              gzc_str_from_cstr(all_ascii_whitespace)) == GZC_OK,
          "accept every ASCII JSON whitespace byte") != 0) {
    return 1;
  }

  int64_t parsed = -1;
  if (expect(
          gzc_json_parse_i64(gzc_str_from_cstr("0"), &parsed) == GZC_OK &&
              parsed == 0,
          "accept lower ASCII digit boundary") != 0 ||
      expect(
          gzc_json_parse_i64(gzc_str_from_cstr("9"), &parsed) == GZC_OK &&
              parsed == 9,
          "accept upper ASCII digit boundary") != 0 ||
      expect(
          gzc_json_parse_i64(gzc_str_from_cstr("/"), &parsed) ==
              GZC_ERR_JSON,
          "reject byte below ASCII digit range") != 0 ||
      expect(
          gzc_json_parse_i64(gzc_str_from_cstr(":"), &parsed) ==
              GZC_ERR_JSON,
          "reject byte above ASCII digit range") != 0) {
    return 1;
  }

  const char high_digit_bytes[] = {(char)0x80, (char)0xff};
  for (size_t i = 0; i < sizeof(high_digit_bytes); ++i) {
    if (expect(
            gzc_json_parse_i64(
                gzc_str_from_parts(&high_digit_bytes[i], 1), &parsed) ==
                GZC_ERR_JSON,
            "reject non-ASCII byte as a digit") != 0) {
      return 1;
    }
  }

  const char high_separator_json[] = {
      '{', '"', 'v', '"', ':', '0', (char)0x80, '}'};
  if (expect(
          gzc_json_validate_object(gzc_str_from_parts(
              high_separator_json, sizeof(high_separator_json))) ==
              GZC_ERR_JSON,
          "reject non-ASCII byte as a JSON separator") != 0) {
    return 1;
  }

  const char high_string_json[] = {
      '{', '"', 'v', '"', ':', '"', (char)0x80, (char)0xff, '"', '}'};
  return expect(
      gzc_json_validate_object(gzc_str_from_parts(
          high_string_json, sizeof(high_string_json))) == GZC_OK,
      "preserve high bytes inside a delimited JSON string");
}

static int test_device_control_payload_bounds(void) {
  uint8_t buffer[gizclaw_rpc_v1_ClientWifiScanResponse_size];
  gizclaw_rpc_v1_ClientWifiSavedForgetRequest forget =
      gizclaw_rpc_v1_ClientWifiSavedForgetRequest_init_zero;
  memset(forget.ssid, 'a', 32);
  forget.ssid[32] = '\0';
  pb_ostream_t output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientWifiSavedForgetRequest_fields, &forget),
             "32-byte ssid encodes within the nanopb bound") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ClientWifiSavedForgetRequest decoded =
      gizclaw_rpc_v1_ClientWifiSavedForgetRequest_init_zero;
  pb_istream_t input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientWifiSavedForgetRequest_fields, &decoded) &&
                 strcmp(decoded.ssid, forget.ssid) == 0,
             "32-byte ssid round trips") != 0) {
    return 1;
  }

  /* A 33-byte ssid is a valid protobuf string but exceeds the bounded field. */
  uint8_t oversized[64];
  size_t oversized_len = 0;
  oversized[oversized_len++] = 0x0a;
  oversized[oversized_len++] = 33;
  memset(oversized + oversized_len, 'b', 33);
  oversized_len += 33;
  input = pb_istream_from_buffer(oversized, oversized_len);
  decoded = (gizclaw_rpc_v1_ClientWifiSavedForgetRequest)
      gizclaw_rpc_v1_ClientWifiSavedForgetRequest_init_zero;
  if (expect(!pb_decode(&input, gizclaw_rpc_v1_ClientWifiSavedForgetRequest_fields, &decoded),
             "33-byte ssid is rejected by the nanopb bound") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ClientWifiConnectRequest connect =
      gizclaw_rpc_v1_ClientWifiConnectRequest_init_zero;
  memset(connect.ssid, 's', 32);
  connect.ssid[32] = '\0';
  connect.has_passphrase = true;
  memset(connect.passphrase, 'p', 63);
  connect.passphrase[63] = '\0';
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientWifiConnectRequest_fields,
                       &connect),
             "maximum Wi-Fi connect credentials encode") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ClientWifiScanResponse scan =
      gizclaw_rpc_v1_ClientWifiScanResponse_init_zero;
  scan.networks_count = 32;
  for (size_t i = 0; i < scan.networks_count; i++) {
    memset(scan.networks[i].ssid, 's', 32);
    scan.networks[i].ssid[32] = '\0';
    scan.networks[i].has_bssid = true;
    memcpy(scan.networks[i].bssid, "aa:bb:cc:dd:ee:ff", 18);
    scan.networks[i].has_security = true;
    memcpy(scan.networks[i].security, "wpa3", 5);
  }
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientWifiScanResponse_fields,
                       &scan),
             "maximum Wi-Fi scan response encodes") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ClientDeviceSoundPlayRequest sound =
      gizclaw_rpc_v1_ClientDeviceSoundPlayRequest_init_zero;
  memset(sound.sound, 'c', 32);
  sound.sound[32] = '\0';
  sound.has_duration_ms = true;
  sound.duration_ms = 1500;
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientDeviceSoundPlayRequest_fields, &sound),
             "32-byte sound encodes within the nanopb bound") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ClientDeviceSoundPlayRequest decoded_sound =
      gizclaw_rpc_v1_ClientDeviceSoundPlayRequest_init_zero;
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientDeviceSoundPlayRequest_fields, &decoded_sound) &&
                 strcmp(decoded_sound.sound, sound.sound) == 0 &&
                 decoded_sound.has_duration_ms && decoded_sound.duration_ms == 1500,
             "sound request round trips") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ClientWifiSavedListResponse saved =
      gizclaw_rpc_v1_ClientWifiSavedListResponse_init_zero;
  saved.networks_count = 2;
  strcpy(saved.networks[0].ssid, "home");
  strcpy(saved.networks[1].ssid, "office");
  uint8_t saved_buffer[256];
  output = pb_ostream_from_buffer(saved_buffer, sizeof(saved_buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientWifiSavedListResponse_fields, &saved),
             "saved network list encodes") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ClientWifiSavedListResponse decoded_saved =
      gizclaw_rpc_v1_ClientWifiSavedListResponse_init_zero;
  input = pb_istream_from_buffer(saved_buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientWifiSavedListResponse_fields, &decoded_saved) &&
                 decoded_saved.networks_count == 2 &&
                 strcmp(decoded_saved.networks[1].ssid, "office") == 0,
             "saved network list round trips") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ClientDeviceStatusGetResponse volume =
      gizclaw_rpc_v1_ClientDeviceStatusGetResponse_init_zero;
  volume.has_value = true;
  volume.value.has_volume = true;
  volume.value.volume = 35;
  volume.value.has_muted = true;
  volume.value.muted = true;
  output = pb_ostream_from_buffer(saved_buffer, sizeof(saved_buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientDeviceStatusGetResponse_fields, &volume),
             "volume response with PeerStatus encodes") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ClientDeviceStatusGetResponse decoded_volume =
      gizclaw_rpc_v1_ClientDeviceStatusGetResponse_init_zero;
  input = pb_istream_from_buffer(saved_buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientDeviceStatusGetResponse_fields, &decoded_volume) &&
                 decoded_volume.has_value && decoded_volume.value.has_volume &&
                 decoded_volume.value.volume == 35 && decoded_volume.value.muted,
             "volume response round trips") != 0) {
    return 1;
  }
  return 0;
}

/*
 * Find, social ping and public profile payloads decode into fixed nanopb
 * buffers, so every field must round trip at its declared bound and one byte
 * or one item past it must be rejected rather than truncated.
 */
static int test_social_profile_payload_bounds(void) {
  static uint8_t buffer[gizclaw_rpc_v1_ProfileGetResponse_size];
  static gizclaw_rpc_v1_ProfileGetResponse profiles;
  static gizclaw_rpc_v1_ProfileGetResponse decoded_profiles;

  gizclaw_rpc_v1_ClientDeviceFindRequest find =
      gizclaw_rpc_v1_ClientDeviceFindRequest_init_zero;
  find.has_duration_ms = true;
  find.duration_ms = INT64_MAX;
  pb_ostream_t output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientDeviceFindRequest_fields, &find) &&
                 output.bytes_written <= gizclaw_rpc_v1_ClientDeviceFindRequest_size,
             "find request with maximum duration encodes") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ClientDeviceFindRequest decoded_find =
      gizclaw_rpc_v1_ClientDeviceFindRequest_init_zero;
  pb_istream_t input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientDeviceFindRequest_fields, &decoded_find) &&
                 decoded_find.has_duration_ms && decoded_find.duration_ms == INT64_MAX,
             "find request duration round trips") != 0) {
    return 1;
  }
  decoded_find = (gizclaw_rpc_v1_ClientDeviceFindRequest)
      gizclaw_rpc_v1_ClientDeviceFindRequest_init_zero;
  input = pb_istream_from_buffer(buffer, 0);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientDeviceFindRequest_fields, &decoded_find) &&
                 !decoded_find.has_duration_ms,
             "empty find request leaves the duration to the device") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ClientSocialPingRequest ping =
      gizclaw_rpc_v1_ClientSocialPingRequest_init_zero;
  memset(ping.from_peer_public_key, 'k', 64);
  ping.from_peer_public_key[64] = '\0';
  ping.has_from_display_name = true;
  memset(ping.from_display_name, 'd', 256);
  ping.from_display_name[256] = '\0';
  ping.has_friend_group_name = true;
  memset(ping.friend_group_name, 'g', 255);
  ping.friend_group_name[255] = '\0';
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ClientSocialPingRequest_fields, &ping) &&
                 output.bytes_written == gizclaw_rpc_v1_ClientSocialPingRequest_size,
             "social ping request with every field at its bound encodes") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ClientSocialPingRequest decoded_ping =
      gizclaw_rpc_v1_ClientSocialPingRequest_init_zero;
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ClientSocialPingRequest_fields, &decoded_ping) &&
                 strcmp(decoded_ping.from_peer_public_key, ping.from_peer_public_key) == 0 &&
                 decoded_ping.has_from_display_name &&
                 strcmp(decoded_ping.from_display_name, ping.from_display_name) == 0 &&
                 decoded_ping.has_friend_group_name &&
                 strcmp(decoded_ping.friend_group_name, ping.friend_group_name) == 0,
             "social ping request round trips") != 0) {
    return 1;
  }

  /* A friend ping carries no group name; its absence must survive decoding. */
  ping.has_friend_group_name = false;
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  decoded_ping = (gizclaw_rpc_v1_ClientSocialPingRequest)
      gizclaw_rpc_v1_ClientSocialPingRequest_init_zero;
  bool ok = pb_encode(&output, gizclaw_rpc_v1_ClientSocialPingRequest_fields, &ping);
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(ok &&
                 pb_decode(&input, gizclaw_rpc_v1_ClientSocialPingRequest_fields, &decoded_ping) &&
                 decoded_ping.has_from_display_name && !decoded_ping.has_friend_group_name,
             "friend ping request omits the group name") != 0) {
    return 1;
  }

  /* A 257-byte display name is valid protobuf but exceeds the bounded field. */
  size_t oversized_len = 0;
  buffer[oversized_len++] = 0x12;
  buffer[oversized_len++] = 0x81;
  buffer[oversized_len++] = 0x02;
  memset(buffer + oversized_len, 'd', 257);
  oversized_len += 257;
  input = pb_istream_from_buffer(buffer, oversized_len);
  decoded_ping = (gizclaw_rpc_v1_ClientSocialPingRequest)
      gizclaw_rpc_v1_ClientSocialPingRequest_init_zero;
  if (expect(!pb_decode(&input, gizclaw_rpc_v1_ClientSocialPingRequest_fields, &decoded_ping),
             "257-byte display name is rejected by the nanopb bound") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_FriendPingResponse friend_ping =
      gizclaw_rpc_v1_FriendPingResponse_init_zero;
  friend_ping.result = gizclaw_rpc_v1_SocialPingResult_SOCIAL_PING_RESULT_RATE_LIMITED;
  friend_ping.delivered_count = 0;
  friend_ping.has_retry_after_seconds = true;
  friend_ping.retry_after_seconds = 60;
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_FriendPingResponse_fields, &friend_ping) &&
                 output.bytes_written <= gizclaw_rpc_v1_FriendPingResponse_size,
             "rate-limited friend ping response encodes") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_FriendPingResponse decoded_friend_ping =
      gizclaw_rpc_v1_FriendPingResponse_init_zero;
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_FriendPingResponse_fields, &decoded_friend_ping) &&
                 decoded_friend_ping.result ==
                     gizclaw_rpc_v1_SocialPingResult_SOCIAL_PING_RESULT_RATE_LIMITED &&
                 decoded_friend_ping.delivered_count == 0 &&
                 decoded_friend_ping.has_retry_after_seconds &&
                 decoded_friend_ping.retry_after_seconds == 60,
             "friend ping response round trips retry_after_seconds") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_FriendGroupPingResponse group_ping =
      gizclaw_rpc_v1_FriendGroupPingResponse_init_zero;
  group_ping.result = gizclaw_rpc_v1_SocialPingResult_SOCIAL_PING_RESULT_DELIVERED;
  group_ping.delivered_count = INT32_MAX;
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_FriendGroupPingResponse_fields, &group_ping),
             "delivered group ping response encodes") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_FriendGroupPingResponse decoded_group_ping =
      gizclaw_rpc_v1_FriendGroupPingResponse_init_zero;
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_FriendGroupPingResponse_fields, &decoded_group_ping) &&
                 decoded_group_ping.result ==
                     gizclaw_rpc_v1_SocialPingResult_SOCIAL_PING_RESULT_DELIVERED &&
                 decoded_group_ping.delivered_count == INT32_MAX &&
                 !decoded_group_ping.has_retry_after_seconds,
             "group ping response round trips without retry_after_seconds") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_ProfileGetRequest lookup = gizclaw_rpc_v1_ProfileGetRequest_init_zero;
  lookup.peer_public_keys_count = 16;
  for (size_t i = 0; i < 16; i++) {
    memset(lookup.peer_public_keys[i], (int)('a' + i), 64);
    lookup.peer_public_keys[i][64] = '\0';
  }
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ProfileGetRequest_fields, &lookup) &&
                 output.bytes_written == gizclaw_rpc_v1_ProfileGetRequest_size,
             "16-key profile lookup encodes") != 0) {
    return 1;
  }
  size_t lookup_len = output.bytes_written;
  gizclaw_rpc_v1_ProfileGetRequest decoded_lookup =
      gizclaw_rpc_v1_ProfileGetRequest_init_zero;
  input = pb_istream_from_buffer(buffer, lookup_len);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ProfileGetRequest_fields, &decoded_lookup) &&
                 decoded_lookup.peer_public_keys_count == 16 &&
                 strcmp(decoded_lookup.peer_public_keys[15], lookup.peer_public_keys[15]) == 0,
             "16-key profile lookup round trips") != 0) {
    return 1;
  }
  /* Append a 17th key: the repeated field is capped at 16 items. */
  buffer[lookup_len] = 0x0a;
  buffer[lookup_len + 1] = 64;
  memset(buffer + lookup_len + 2, 'q', 64);
  input = pb_istream_from_buffer(buffer, lookup_len + 66);
  decoded_lookup = (gizclaw_rpc_v1_ProfileGetRequest)
      gizclaw_rpc_v1_ProfileGetRequest_init_zero;
  if (expect(!pb_decode(&input, gizclaw_rpc_v1_ProfileGetRequest_fields, &decoded_lookup),
             "17-key profile lookup is rejected by the nanopb bound") != 0) {
    return 1;
  }

  profiles = (gizclaw_rpc_v1_ProfileGetResponse)gizclaw_rpc_v1_ProfileGetResponse_init_zero;
  profiles.items_count = 16;
  for (size_t i = 0; i < 16; i++) {
    gizclaw_rpc_v1_PublicProfile *item = &profiles.items[i];
    memset(item->peer_public_key, (int)('a' + i), 64);
    item->peer_public_key[64] = '\0';
    item->has_display_name = true;
    memset(item->display_name, 'n', 256);
    item->display_name[256] = '\0';
    item->has_emoji = true;
    memset(item->emoji, 'e', 64);
    item->emoji[64] = '\0';
  }
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (expect(pb_encode(&output, gizclaw_rpc_v1_ProfileGetResponse_fields, &profiles) &&
                 output.bytes_written == gizclaw_rpc_v1_ProfileGetResponse_size,
             "16-profile response with maximum strings encodes") != 0) {
    return 1;
  }
  decoded_profiles =
      (gizclaw_rpc_v1_ProfileGetResponse)gizclaw_rpc_v1_ProfileGetResponse_init_zero;
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(pb_decode(&input, gizclaw_rpc_v1_ProfileGetResponse_fields, &decoded_profiles) &&
                 decoded_profiles.items_count == 16 &&
                 strcmp(decoded_profiles.items[15].peer_public_key,
                        profiles.items[15].peer_public_key) == 0 &&
                 decoded_profiles.items[15].has_display_name &&
                 strlen(decoded_profiles.items[15].display_name) == 256 &&
                 decoded_profiles.items[15].has_emoji &&
                 strlen(decoded_profiles.items[15].emoji) == 64,
             "16-profile response round trips") != 0) {
    return 1;
  }

  /* A Peer that set neither field keeps both absent after decoding. */
  profiles.items_count = 1;
  profiles.items[0].has_display_name = false;
  profiles.items[0].has_emoji = false;
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  decoded_profiles =
      (gizclaw_rpc_v1_ProfileGetResponse)gizclaw_rpc_v1_ProfileGetResponse_init_zero;
  ok = pb_encode(&output, gizclaw_rpc_v1_ProfileGetResponse_fields, &profiles);
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (expect(ok &&
                 pb_decode(&input, gizclaw_rpc_v1_ProfileGetResponse_fields, &decoded_profiles) &&
                 decoded_profiles.items_count == 1 &&
                 !decoded_profiles.items[0].has_display_name &&
                 !decoded_profiles.items[0].has_emoji,
             "profile without display name or emoji keeps both absent") != 0) {
    return 1;
  }
  return 0;
}

/*
 * Covers every terminal transition that must reach gzc_rpc_complete_cb exactly
 * once, plus the ordering guarantee for streaming requests. The caller owns the
 * only gzc_client_poll() context, so every notification below is synchronous.
 */
static int test_rpc_completion_callbacks(
    gzc_client_t *client,
    fake_webrtc_t *fake,
    gzc_str_t params) {
  gzc_rpc_response_t response;
  gzc_rpc_request_options_t options;
  memset(&options, 0, sizeof(options));
  options.on_complete = record_request_complete;

  fake->response_mode = FAKE_RESPONSE_PROTO;
  complete_log_t unary_log;
  memset(&unary_log, 0, sizeof(unary_log));
  options.complete_userdata = &unary_log;
  gzc_rpc_request_t *request = NULL;
  int rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 5000,
      &options, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, &response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  if (expect(rc == GZC_OK &&
                 complete_log_reports(&unary_log, request, GZC_OK) &&
                 unary_log.records[0].result_id_ok,
             "unary completion runs once with the final result") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  rc = gzc_client_poll(client, 0);
  gzc_rpc_request_cancel(request);
  gzc_rpc_request_cancel(request);
  rc = gzc_rpc_request_result(request, &response);
  if (expect(unary_log.count == 1u && rc == GZC_OK &&
                 str_eq_cstr(response.id, "1"),
             "repeated poll and cancel keep one completion and one result") !=
      0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_destroy(request);
  if (expect(unary_log.count == 1u,
             "destroying a completed request does not notify again") != 0) {
    return 1;
  }

  complete_log_t default_log;
  memset(&default_log, 0, sizeof(default_log));
  request = NULL;
  rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 5000,
      NULL, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, &response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  gzc_rpc_request_destroy(request);
  if (expect(rc == GZC_OK && default_log.count == 0u,
             "a request without completion callback keeps unary behavior") !=
      0) {
    return 1;
  }

  fake->response_mode = FAKE_RESPONSE_BINARY_STREAM;
  stream_order_t order;
  memset(&order, 0, sizeof(order));
  options.on_complete = stream_order_complete;
  options.complete_userdata = &order;
  request = NULL;
  rc = gzc_rpc_request_start_stream(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      params, 5000, stream_order_frame, &order, &options, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_finish_write(request)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, &response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  const rpc_event_t want_order[] = {
      RPC_EVENT_RESPONSE, RPC_EVENT_DATA, RPC_EVENT_DATA, RPC_EVENT_EOS,
      RPC_EVENT_COMPLETE};
  bool order_ok = order.overflow == 0u &&
                  order.count == sizeof(want_order) / sizeof(want_order[0]);
  for (size_t i = 0; order_ok && i < order.count; i++) {
    order_ok = order.events[i] == want_order[i];
  }
  if (expect(rc == GZC_OK && order_ok &&
                 complete_log_reports(&order.complete, request, GZC_OK) &&
                 order.complete.records[0].result_id_ok,
             "streaming reports RESPONSE, DATA, EOS, then COMPLETE") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_destroy(request);

  fake->response_mode = FAKE_RESPONSE_PROTO_OVERSIZED_CONTINUATION;
  stream_order_t codec_order;
  memset(&codec_order, 0, sizeof(codec_order));
  options.complete_userdata = &codec_order;
  request = NULL;
  rc = gzc_rpc_request_start_stream(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      params, 5000, stream_order_frame, &codec_order, &options, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, &response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  if (expect(rc == GZC_ERR_RPC &&
                 complete_log_reports(
                     &codec_order.complete, request, GZC_ERR_RPC),
             "an RPC codec failure notifies completion once") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_destroy(request);

  fake->response_mode = FAKE_RESPONSE_DEFERRED_PROTO;
  options.on_complete = record_request_complete;

  complete_log_t timeout_log;
  memset(&timeout_log, 0, sizeof(timeout_log));
  options.complete_userdata = &timeout_log;
  request = NULL;
  rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 20,
      &options, &request);
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(request, &response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 10);
  }
  if (expect(rc == GZC_ERR_TIMEOUT &&
                 complete_log_reports(
                     &timeout_log, request, GZC_ERR_TIMEOUT),
             "an expired request notifies completion once") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_destroy(request);

  complete_log_t transport_log;
  memset(&transport_log, 0, sizeof(transport_log));
  options.complete_userdata = &transport_log;
  request = NULL;
  rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 5000,
      &options, &request);
  if (expect(rc == GZC_OK && transport_log.count == 0u,
             "a deferred request stays pending before transport failure") !=
      0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  fake->poll_result_once = GZC_ERR_WEBRTC;
  rc = gzc_client_poll(client, 0);
  if (expect(rc == GZC_ERR_WEBRTC &&
                 complete_log_reports(
                     &transport_log, request, GZC_ERR_WEBRTC),
             "a WebRTC transport failure notifies completion once") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  rc = gzc_client_poll(client, 0);
  gzc_rpc_request_destroy(request);
  if (expect(rc == GZC_OK && transport_log.count == 1u,
             "polling after a transport failure does not notify again") != 0) {
    return 1;
  }

  complete_log_t channel_log;
  memset(&channel_log, 0, sizeof(channel_log));
  options.complete_userdata = &channel_log;
  request = NULL;
  fake->last_send_channel = NULL;
  rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 5000,
      &options, &request);
  gzc_rtc_channel_t *request_channel = fake->last_send_channel;
  if (expect(rc == GZC_OK && request_channel != NULL &&
                 channel_log.count == 0u,
             "a deferred request owns an open DataChannel") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rtc_channel_info_t closed_info;
  memset(&closed_info, 0, sizeof(closed_info));
  closed_info.label = gzc_str_from_cstr("giznet/v1/service/0");
  closed_info.ordered = true;
  closed_info.reliable = true;
  fake_emit_channel_state(
      fake, request_channel, &closed_info, GZC_RTC_CHANNEL_CLOSED);
  fake_emit_channel_state(
      fake, request_channel, &closed_info, GZC_RTC_CHANNEL_CLOSED);
  rc = gzc_client_poll(client, 0);
  gzc_rpc_request_destroy(request);
  if (expect(rc == GZC_OK &&
                 complete_log_reports(
                     &channel_log, request, GZC_ERR_CLOSED),
             "a closed DataChannel notifies completion once") != 0) {
    return 1;
  }

  complete_log_t cancel_log;
  memset(&cancel_log, 0, sizeof(cancel_log));
  options.complete_userdata = &cancel_log;
  request = NULL;
  rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 5000,
      &options, &request);
  if (expect(rc == GZC_OK && cancel_log.count == 0u,
             "cancel target stays pending until cancelled") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_cancel(request);
  if (expect(complete_log_reports(&cancel_log, request, GZC_ERR_CLOSED),
             "cancel notifies completion once") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_cancel(request);
  rc = gzc_client_poll(client, 0);
  gzc_rpc_request_destroy(request);
  if (expect(rc == GZC_OK && cancel_log.count == 1u,
             "repeated cancel, poll and destroy do not notify again") != 0) {
    return 1;
  }

  complete_log_t destroy_log;
  memset(&destroy_log, 0, sizeof(destroy_log));
  options.complete_userdata = &destroy_log;
  request = NULL;
  rc = gzc_rpc_request_start(
      client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 5000,
      &options, &request);
  if (expect(rc == GZC_OK && destroy_log.count == 0u,
             "destroy target stays pending until destroyed") != 0) {
    gzc_rpc_request_destroy(request);
    return 1;
  }
  gzc_rpc_request_t *destroyed = request;
  gzc_rpc_request_destroy(request);
  if (expect(complete_log_reports(&destroy_log, destroyed, GZC_ERR_CLOSED),
             "destroying a pending request notifies completion once") != 0) {
    return 1;
  }

  complete_log_t multi_log;
  memset(&multi_log, 0, sizeof(multi_log));
  options.complete_userdata = &multi_log;
  gzc_rpc_request_t *multi[3];
  memset(multi, 0, sizeof(multi));
  rc = GZC_OK;
  for (size_t i = 0; rc == GZC_OK && i < 3u; i++) {
    rc = gzc_rpc_request_start(
        client, 0u, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, params, 30,
        &options, &multi[i]);
  }
  if (expect(rc == GZC_OK && multi_log.count == 0u,
             "three concurrent requests start pending") != 0) {
    for (size_t i = 0; i < 3u; i++) {
      gzc_rpc_request_destroy(multi[i]);
    }
    return 1;
  }
  rc = gzc_client_poll(client, 50);
  bool each_notified = multi_log.count == 3u && multi_log.overflow == 0u;
  for (size_t i = 0; each_notified && i < 3u; i++) {
    bool found = false;
    for (size_t j = 0; !found && j < multi_log.count; j++) {
      found = multi_log.records[j].request == multi[i] &&
              multi_log.records[j].status == GZC_ERR_TIMEOUT;
    }
    each_notified = found;
  }
  for (size_t i = 0; i < 3u; i++) {
    gzc_rpc_request_destroy(multi[i]);
  }
  if (expect(rc == GZC_OK && each_notified,
             "one poll notifies every request it terminates") != 0) {
    return 1;
  }

  fake->response_mode = FAKE_RESPONSE_PROTO;
  return 0;
}

static bool encode_metadata_value(pb_ostream_t *stream, const pb_field_t *field, void *const *arg) {
  const char *value = (const char *)*arg;
  return pb_encode_tag_for_field(stream, field) && pb_encode_string(stream, (const pb_byte_t *)value, strlen(value));
}

typedef struct {
  char value[512];
} metadata_value_t;

static bool decode_metadata_value(pb_istream_t *stream, const pb_field_t *field, void **arg) {
  (void)field;
  metadata_value_t *value = (metadata_value_t *)*arg;
  if (stream->bytes_left >= sizeof(value->value)) {
    return false;
  }
  size_t length = stream->bytes_left;
  if (!pb_read(stream, (pb_byte_t *)value->value, length)) {
    return false;
  }
  value->value[length] = '\0';
  return true;
}

typedef struct {
  gizclaw_rpc_v1_WorkspaceListRequest request;
  metadata_value_t cursor;
  metadata_value_t prefix;
} workspace_list_capture_t;

static bool decode_workspace_list_payload(pb_istream_t *stream, const pb_field_t *field, void **arg) {
  (void)field;
  workspace_list_capture_t *capture = (workspace_list_capture_t *)*arg;
  return pb_decode(stream, gizclaw_rpc_v1_WorkspaceListRequest_fields, &capture->request);
}

static int test_workspace_list_rpc(gzc_client_t *client, fake_webrtc_t *fake) {
  fake->response_mode = FAKE_RESPONSE_WORKSPACE_LIST;
  for (int state = 0; state < 3; ++state) {
    gizclaw_rpc_v1_WorkspaceListRequest request = gizclaw_rpc_v1_WorkspaceListRequest_init_zero;
    request.has_system = state != 0;
    request.system = state == 2;
    request.has_limit = true;
    request.limit = 2;
    request.cursor.funcs.encode = encode_metadata_value;
    request.cursor.arg = (void *)"page-one";
    request.prefix.funcs.encode = encode_metadata_value;
    request.prefix.arg = (void *)"archive-";
    gzc_buf_t params;
    gzc_buf_init(&params);
    int rc = encode_test_pb_message(fake->platform, gizclaw_rpc_v1_WorkspaceListRequest_fields, &request, &params);
    gzc_rpc_response_t response = {0};
    if (rc == GZC_OK) {
      rc = test_rpc_call(client, gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_WORKSPACE_LIST, gzc_str_from_parts((const char *)params.data, params.len), &response);
    }
    gzc_buf_free(&params, fake->platform);
    if (expect(rc == GZC_OK, "Workspace list request completes through the C RPC lifecycle") != 0) {
      return 1;
    }
    gzc_rpc_frame_t frame;
    rc = gzc_rpc_frame_decode(fake->sent.data, first_frame_size(&fake->sent), &frame);
    workspace_list_capture_t capture = {0};
    capture.request.cursor.funcs.decode = decode_metadata_value;
    capture.request.cursor.arg = &capture.cursor;
    capture.request.prefix.funcs.decode = decode_metadata_value;
    capture.request.prefix.arg = &capture.prefix;
    gizclaw_rpc_v1_RpcRequest envelope = gizclaw_rpc_v1_RpcRequest_init_zero;
    envelope.payload.funcs.decode = decode_workspace_list_payload;
    envelope.payload.arg = &capture;
    if (rc == GZC_OK) {
      rc = decode_test_pb_message(gzc_str_from_parts((const char *)frame.data, frame.len), gizclaw_rpc_v1_RpcRequest_fields, &envelope);
    }
    if (expect(rc == GZC_OK && frame.type == GZC_RPC_FRAME_BINARY && envelope.method == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_WORKSPACE_LIST && capture.request.has_system == request.has_system && capture.request.system == request.system && capture.request.has_limit && capture.request.limit == 2 && strcmp(capture.cursor.value, "page-one") == 0 && strcmp(capture.prefix.value, "archive-") == 0, "C request envelope preserves system presence, cursor, limit and prefix") != 0) {
      return 1;
    }
    gizclaw_rpc_v1_WorkspaceListResponse page = gizclaw_rpc_v1_WorkspaceListResponse_init_zero;
    metadata_value_t profile = {0};
    metadata_value_t revision = {0};
    metadata_value_t cursor = {0};
    size_t items = 0;
    page.items.funcs.decode = count_repeated_message;
    page.items.arg = &items;
    page.next_cursor.funcs.decode = decode_metadata_value;
    page.next_cursor.arg = &cursor;
    page.runtime_profile_name.funcs.decode = decode_metadata_value;
    page.runtime_profile_name.arg = &profile;
    page.runtime_profile_revision.funcs.decode = decode_metadata_value;
    page.runtime_profile_revision.arg = &revision;
    rc = decode_test_pb_message(response.result_payload, gizclaw_rpc_v1_WorkspaceListResponse_fields, &page);
    if (expect(rc == GZC_OK && items == 0 && !page.has_next && cursor.value[0] == '\0' && strcmp(profile.value, "profile") == 0 && strcmp(revision.value, "revision") == 0, "C Workspace list response decodes an empty terminal page and profile identity") != 0) {
      return 1;
    }
  }
  fake->response_mode = FAKE_RESPONSE_PROTO;
  return 0;
}

static int test_firmware_metadata(void) {
  const char *values[] = {"{\"version\":\"1.2.3\",\"urls\":[\"https://firmware.example/ap.bin\",\"https://firmware.example/cp.bin\"]}", "\"hello\"", "9007199254740993", "true", "[1,\"x\",null]", "null"};
  for (size_t i = 0; i < sizeof(values) / sizeof(values[0]); ++i) {
    gizclaw_rpc_v1_FirmwareMetadataGetResponse source = gizclaw_rpc_v1_FirmwareMetadataGetResponse_init_zero;
    gizclaw_rpc_v1_FirmwareMetadataGetResponse decoded = gizclaw_rpc_v1_FirmwareMetadataGetResponse_init_zero;
    _Static_assert(sizeof(source) < 128, "metadata JSON must use a callback");
    memcpy(source.key, "modem", 6);
    source.value.funcs.encode = encode_metadata_value;
    source.value.arg = (void *)values[i];
    uint8_t buffer[512];
    pb_ostream_t output = pb_ostream_from_buffer(buffer, sizeof(buffer));
    if (!pb_encode(&output, gizclaw_rpc_v1_FirmwareMetadataGetResponse_fields, &source)) {
      return 1;
    }
    metadata_value_t result = {0};
    decoded.value.funcs.decode = decode_metadata_value;
    decoded.value.arg = &result;
    pb_istream_t input = pb_istream_from_buffer(buffer, output.bytes_written);
    if (expect(pb_decode(&input, gizclaw_rpc_v1_FirmwareMetadataGetResponse_fields, &decoded) && strcmp(decoded.key, source.key) == 0 && strcmp(result.value, values[i]) == 0, "firmware metadata preserves every JSON value kind") != 0) {
      return 1;
    }
  }
  return 0;
}

static int test_firmware_version(void) {
  gizclaw_rpc_v1_FirmwareGetResponse source =
      gizclaw_rpc_v1_FirmwareGetResponse_init_zero;
  gizclaw_rpc_v1_FirmwareGetResponse decoded =
      gizclaw_rpc_v1_FirmwareGetResponse_init_zero;
  _Static_assert(sizeof(source.version) == 129, "firmware version capacity");
  source.has_version = true;
  memcpy(source.version, "1.2.3+", 6);
  memset(source.version + 6, 'a', 122);
  source.version[128] = '\0';
  uint8_t buffer[512];
  pb_ostream_t output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (!pb_encode(&output, gizclaw_rpc_v1_FirmwareGetResponse_fields, &source)) {
    return 1;
  }
  pb_istream_t input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (!pb_decode(&input, gizclaw_rpc_v1_FirmwareGetResponse_fields, &decoded) ||
      !decoded.has_version || strcmp(decoded.version, source.version) != 0) {
    return 1;
  }
  source.has_version = false;
  output = pb_ostream_from_buffer(buffer, sizeof(buffer));
  if (!pb_encode(&output, gizclaw_rpc_v1_FirmwareGetResponse_fields, &source)) {
    return 1;
  }
  input = pb_istream_from_buffer(buffer, output.bytes_written);
  if (!pb_decode(&input, gizclaw_rpc_v1_FirmwareGetResponse_fields, &decoded) ||
      decoded.has_version) {
    return 1;
  }
  /* Field 6, length-delimited, 129-byte payload exceeds the string bound. */
  buffer[0] = 0x32;
  buffer[1] = 0x81;
  buffer[2] = 0x01;
  memset(buffer + 3, 'a', 129);
  input = pb_istream_from_buffer(buffer, 132);
  return pb_decode(&input, gizclaw_rpc_v1_FirmwareGetResponse_fields, &decoded) ? 1 : 0;
}

static int test_firmware_metadata_getter(gzc_client_t *client, fake_webrtc_t *fake) {
  gzc_rpc_request_t *request = NULL;
  const char *invalid_keys[] = {"", "../modem", "-modem", "bad key"};
  for (size_t i = 0; i < sizeof(invalid_keys) / sizeof(invalid_keys[0]); ++i) {
    if (expect(gzc_client_get_firmware_metadata(client, gzc_str_from_cstr(invalid_keys[i]), 1000, NULL, &request) == GZC_ERR_INVALID_ARGUMENT && request == NULL, "metadata getter rejects invalid keys") != 0) {
      return 1;
    }
  }
  char oversized[65];
  memset(oversized, 'a', sizeof(oversized));
  if (expect(gzc_client_get_firmware_metadata(client, gzc_str_from_parts(oversized, sizeof(oversized)), 1000, NULL, &request) == GZC_ERR_INVALID_ARGUMENT && request == NULL, "metadata getter bounds key before copying") != 0) {
    return 1;
  }
  fake_response_mode_t previous_mode = fake->response_mode;
  fake->response_mode = FAKE_RESPONSE_FIRMWARE_METADATA;
  int rc = gzc_client_get_firmware_metadata(client, gzc_str_from_cstr("modem"), 1000, NULL, &request);
  gzc_rpc_response_t response = {0};
  for (size_t i = 0; rc == GZC_OK && i < 100; ++i) {
    int result = gzc_rpc_request_result(request, &response);
    if (result != GZC_ERR_WOULD_BLOCK) {
      rc = result;
      break;
    }
    rc = gzc_client_poll(client, 0);
  }
  if (rc == GZC_OK && !response.has_error) {
    gizclaw_rpc_v1_FirmwareMetadataGetResponse decoded = gizclaw_rpc_v1_FirmwareMetadataGetResponse_init_zero;
    metadata_value_t value = {0};
    decoded.value.funcs.decode = decode_metadata_value;
    decoded.value.arg = &value;
    rc = decode_test_pb_message(response.result_payload, gizclaw_rpc_v1_FirmwareMetadataGetResponse_fields, &decoded);
    if (rc == GZC_OK && (strcmp(decoded.key, "modem") != 0 || strcmp(value.value, "null") != 0)) {
      rc = GZC_ERR_RPC;
    }
    gzc_rpc_frame_t frame;
    unsigned method = 0;
    if (rc == GZC_OK) {
      rc = gzc_rpc_frame_decode(fake->sent.data, first_frame_size(&fake->sent), &frame);
    }
    if (rc == GZC_OK) {
      rc = read_test_proto_method_id(gzc_str_from_parts((const char *)frame.data, frame.len), &method);
    }
    if (rc == GZC_OK && method != gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_FIRMWARE_METADATA_GET) {
      rc = GZC_ERR_RPC;
    }
  } else if (rc == GZC_OK) {
    rc = GZC_ERR_RPC;
  }
  gzc_rpc_request_destroy(request);
  fake->response_mode = previous_mode;
  return expect(rc == GZC_OK, "named metadata getter sends the method and decodes a JSON null result");
}

static int test_admission_signaling(const gzc_platform_t *platform, const gzc_platform_crypto_t *crypto) {
  gzc_signaling_config_t cfg = {0};
  cfg.platform = platform;
  cfg.crypto = crypto;
  cfg.signaling_url = gzc_str_from_cstr("https://example.invalid/webrtc/v1/offer");
  memset(cfg.private_key.bytes, 1, sizeof(cfg.private_key.bytes));
  memset(cfg.remote_public_key.bytes, 2, sizeof(cfg.remote_public_key.bytes));
  giznet_v1_AdmissionCredential credential = giznet_v1_AdmissionCredential_init_zero;
  if (expect(gzc_registration_token_credential(gzc_str_from_cstr("token"), &credential) == GZC_OK,
             "registration-token helper constructs structured credential") != 0)
    return 1;
  if (expect(sizeof(credential) <= 652, "bounded MCU credential struct") != 0)
    return 1;
  char boundary_token[513];
  memset(boundary_token, 'x', sizeof(boundary_token));
  if (expect(gzc_registration_token_credential(gzc_str_from_parts(boundary_token, 512), &credential) == GZC_OK,
             "512-byte token helper accepted") != 0 ||
      expect(gzc_registration_token_credential(gzc_str_from_parts(boundary_token, 513), &credential) == GZC_ERR_INVALID_ARGUMENT,
             "513-byte token helper rejected") != 0)
    return 1;
  if (gzc_registration_token_credential(gzc_str_from_cstr("token"), &credential) != GZC_OK)
    return 1;
  size_t size = 0;
  uint8_t small[1];
  if (expect(gzc_signaling_encode_admission_credential(&credential, NULL, 0, &size) == GZC_OK && size == 41,
             "credential sizing uses no temporary encoding buffer") != 0 ||
      expect(gzc_signaling_encode_admission_credential(&credential, small, sizeof(small), &size) == GZC_ERR_INVALID_ARGUMENT && size == 0,
             "credential encoder rejects a short output buffer") != 0)
    return 1;
  const uint8_t expected[] = {0x47, 0x5a, 0x4f, 0x46, 0x01, 0x00, 0x29, 0x08, 0x01, 0x12, 0x1e, 0x67, 0x69, 0x7a, 0x63, 0x6c, 0x61, 0x77, 0x2e, 0x63, 0x6f, 0x6d, 0x2f, 0x72, 0x65, 0x67, 0x69, 0x73, 0x74, 0x72, 0x61, 0x74, 0x69, 0x6f, 0x6e, 0x5f, 0x74, 0x6f, 0x6b, 0x65, 0x6e, 0x1a, 0x05, 0x74, 0x6f, 0x6b, 0x65, 0x6e, 0x76, 0x3d, 0x30, 0x0d, 0x0a};
  gzc_signaling_exchange_t exchange;
  gzc_http_request_t request;
  gzc_signaling_exchange_init(&exchange);
  if (expect(gzc_signaling_build_offer_request_with_credential(&cfg,
                                                               gzc_str_from_parts("x", GZC_SIGNALING_MAX_OFFER_SDP_BYTES + 1u), &credential, &exchange, &request) == GZC_ERR_INVALID_ARGUMENT,
             "oversized SDP rejected before reading or allocating") != 0)
    return 1;
  int rc = gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0\r\n"), &credential, &exchange, &request);
  if (expect(rc == GZC_OK && request.body_len == sizeof(expected) &&
                 memcmp(request.body, expected, sizeof(expected)) == 0 &&
                 request.header_count == GZC_SIGNALING_HEADER_COUNT,
             "AEAD input matches shared admission vector with unchanged headers") != 0)
    return 1;
  gzc_signaling_exchange_free(&exchange, platform);
  rc = gzc_signaling_build_offer_request(&cfg, gzc_str_from_cstr("v=0\r\n"), &exchange, &request);
  if (expect(rc == GZC_OK && request.body_len == 5u && memcmp(request.body, "v=0\r\n", 5u) == 0,
             "old builder preserves bare SDP") != 0)
    return 1;
  gzc_signaling_exchange_free(&exchange, platform);
  giznet_v1_AdmissionCredential maximum = giznet_v1_AdmissionCredential_init_zero;
  maximum.version = 1;
  strcpy(maximum.type, "x");
  memset(maximum.value, 'x', 512);
  rc = gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0"), &maximum, &exchange, &request);
  if (expect(rc == GZC_OK && request.body_len == 7u + 520u + 3u && request.body[5] == 2 && request.body[6] == 8,
             "512 value bytes accepted") != 0)
    return 1;
  gzc_signaling_exchange_free(&exchange, platform);
  maximum.value[512] = 'x';
  if (expect(gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0"), &maximum, &exchange, &request) == GZC_ERR_INVALID_ARGUMENT,
             "513 value bytes rejected") != 0)
    return 1;
  memset(maximum.type, 'x', sizeof(maximum.type));
  if (expect(gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0"), &maximum, &exchange, &request) == GZC_ERR_INVALID_ARGUMENT,
             "unterminated type rejected") != 0)
    return 1;
  maximum = (giznet_v1_AdmissionCredential)giznet_v1_AdmissionCredential_init_zero;
  if (expect(gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0"), &maximum, &exchange, &request) == GZC_ERR_INVALID_ARGUMENT,
             "empty message cannot become absent credential") != 0)
    return 1;
  cfg.cipher_mode = GZC_CIPHER_PLAINTEXT;
  if (expect(gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0"), &credential, &exchange, &request) == GZC_ERR_INVALID_ARGUMENT,
             "plaintext admission rejected") != 0)
    return 1;
  cfg.cipher_mode = GZC_CIPHER_CHACHA20_POLY1305;
  fail_next_realloc = true;
  rc = gzc_signaling_build_offer_request_with_credential(&cfg, gzc_str_from_cstr("v=0"), &credential, &exchange, &request);
  if (expect(rc == GZC_ERR_NO_MEMORY && !fail_next_realloc, "envelope allocation failure propagates") != 0)
    return 1;
  gzc_signaling_exchange_free(&exchange, platform);

  // The same default-field and UTF-8 protobuf vectors as Go, JS and Dart.
  const uint8_t utf8_expected[] = {0x08, 0x02, 0x12, 0x06, 0x63, 0x75, 0x73, 0x74, 0x6f, 0x6d, 0x1a, 0x06, 0xe4, 0xbb, 0xa4, 0xe7, 0x89, 0x8c};
  uint8_t encoded[64];
  size_t encoded_len = 0;
  credential.version = 2;
  strcpy(credential.type, "custom");
  strcpy(credential.value, "令牌");
  if (expect(gzc_signaling_encode_admission_credential(&credential, encoded, sizeof(encoded), &encoded_len) == GZC_OK &&
                 encoded_len == sizeof(utf8_expected) && memcmp(encoded, utf8_expected, encoded_len) == 0,
             "UTF-8 protobuf vector") != 0)
    return 1;
  giznet_v1_AdmissionCredential decoded = giznet_v1_AdmissionCredential_init_zero;
  pb_istream_t input = pb_istream_from_buffer(encoded, encoded_len);
  if (expect(pb_decode(&input, giznet_v1_AdmissionCredential_fields, &decoded) && decoded.version == 2 &&
                 strcmp(decoded.type, "custom") == 0 && strcmp(decoded.value, "令牌") == 0,
             "nanopb decodes structured fields") != 0)
    return 1;
  credential = (giznet_v1_AdmissionCredential)giznet_v1_AdmissionCredential_init_zero;
  strcpy(credential.type, "x");
  const uint8_t default_expected[] = {0x12, 0x01, 0x78};
  if (expect(gzc_signaling_encode_admission_credential(&credential, encoded, sizeof(encoded), &encoded_len) == GZC_OK &&
                 encoded_len == sizeof(default_expected) && memcmp(encoded, default_expected, encoded_len) == 0,
             "default scalar fields are omitted") != 0)
    return 1;
  if (expect(gzc_registration_token_credential(gzc_str_from_cstr("token"), NULL) == GZC_ERR_INVALID_ARGUMENT &&
                 gzc_registration_token_credential(gzc_str_from_parts(NULL, 1), &credential) == GZC_ERR_INVALID_ARGUMENT &&
                 gzc_registration_token_credential(gzc_str_from_parts("a\0b", 3), &credential) == GZC_ERR_INVALID_ARGUMENT,
             "helper validates output and token pointers and embedded NUL") != 0)
    return 1;
  return 0;
}

static int test_mhs_codec(void) {
  gizclaw_rpc_v1_ClientMhsV0ReadRequest request = gizclaw_rpc_v1_ClientMhsV0ReadRequest_init_zero;
  gizclaw_rpc_v1_ClientMhsV0ReadRequest decoded = gizclaw_rpc_v1_ClientMhsV0ReadRequest_init_zero;
  uint8_t bytes[512];
  strcpy(request.id, "display.main");
  request.hwd = gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_DISPLAY;
  pb_ostream_t out = pb_ostream_from_buffer(bytes, sizeof(bytes));
  if (!pb_encode(&out, gizclaw_rpc_v1_ClientMhsV0ReadRequest_fields, &request))
    return 1;
  pb_istream_t in = pb_istream_from_buffer(bytes, out.bytes_written);
  if (!pb_decode(&in, gizclaw_rpc_v1_ClientMhsV0ReadRequest_fields, &decoded) ||
      strcmp(decoded.id, "display.main") != 0 || decoded.hwd != gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_DISPLAY)
    return 1;
  gizclaw_rpc_v1_DisplayHwdWriteRequest write = gizclaw_rpc_v1_DisplayHwdWriteRequest_init_zero;
  gizclaw_rpc_v1_DisplayHwdWriteRequest applied = gizclaw_rpc_v1_DisplayHwdWriteRequest_init_zero;
  write.has_brightness_percent = true;
  write.brightness_percent = 0;
  write.has_enabled = true;
  write.enabled = false;
  out = pb_ostream_from_buffer(bytes, sizeof(bytes));
  if (!pb_encode(&out, gizclaw_rpc_v1_DisplayHwdWriteRequest_fields, &write))
    return 1;
  in = pb_istream_from_buffer(bytes, out.bytes_written);
  if (!pb_decode(&in, gizclaw_rpc_v1_DisplayHwdWriteRequest_fields, &applied) ||
      !applied.has_brightness_percent || applied.brightness_percent != 0 || !applied.has_enabled || applied.enabled)
    return 1;
  gizclaw_rpc_v1_BatteryHwdReadResponse battery = gizclaw_rpc_v1_BatteryHwdReadResponse_init_zero;
  gizclaw_rpc_v1_BatteryHwdReadResponse observed = gizclaw_rpc_v1_BatteryHwdReadResponse_init_zero;
  battery.has_percent = true;
  battery.percent = 80.0;
  out = pb_ostream_from_buffer(bytes, sizeof(bytes));
  if (!pb_encode(&out, gizclaw_rpc_v1_BatteryHwdReadResponse_fields, &battery))
    return 1;
  in = pb_istream_from_buffer(bytes, out.bytes_written);
  if (!pb_decode(&in, gizclaw_rpc_v1_BatteryHwdReadResponse_fields, &observed) || !observed.has_percent || observed.percent != 80.0)
    return 1;
  return 0;
}

static bool encode_service_tier(pb_ostream_t *stream, const pb_field_t *field,
                                void *const *arg) {
  const char *tier = (const char *)*arg;
  return pb_encode_tag_for_field(stream, field) &&
         pb_encode_string(stream, (const uint8_t *)tier, strlen(tier));
}

static bool decode_service_tier(pb_istream_t *stream, const pb_field_t *field,
                                void **arg) {
  (void)field;
  char *tier = (char *)*arg;
  size_t len = stream->bytes_left;
  if (len >= 8 || !pb_read(stream, (uint8_t *)tier, len)) {
    return false;
  }
  tier[len] = '\0';
  return true;
}

static int test_model_service_tier(void) {
  gizclaw_rpc_v1_VolcTenantModelProviderData data =
      gizclaw_rpc_v1_VolcTenantModelProviderData_init_zero;
  data.service_tier.funcs.encode = encode_service_tier;
  data.service_tier.arg = (void *)"fast";
  uint8_t bytes[32];
  pb_ostream_t output = pb_ostream_from_buffer(bytes, sizeof(bytes));
  const uint8_t expected[] = {0x72, 0x04, 'f', 'a', 's', 't'};
  if (!pb_encode(&output, gizclaw_rpc_v1_VolcTenantModelProviderData_fields, &data) ||
      output.bytes_written != sizeof(expected) ||
      memcmp(bytes, expected, sizeof(expected)) != 0) {
    return 1;
  }
  gizclaw_rpc_v1_VolcTenantModelProviderData decoded =
      gizclaw_rpc_v1_VolcTenantModelProviderData_init_zero;
  char tier[8] = {0};
  decoded.service_tier.funcs.decode = decode_service_tier;
  decoded.service_tier.arg = tier;
  pb_istream_t input = pb_istream_from_buffer(bytes, output.bytes_written);
  if (!pb_decode(&input, gizclaw_rpc_v1_VolcTenantModelProviderData_fields, &decoded) ||
      strcmp(tier, "fast") != 0) {
    return 1;
  }
  return 0;
}

static bool encode_lua_param(pb_ostream_t *stream, const pb_field_t *field, void *const *arg) {
  return pb_encode_tag_for_field(stream, field) &&
         pb_encode_submessage(stream, gizclaw_rpc_v1_ClientLuaAppRunRequest_ParamsEntry_fields, *arg);
}

static bool decode_lua_param(pb_istream_t *stream, const pb_field_t *field, void **arg) {
  (void)field;
  return pb_decode(stream, gizclaw_rpc_v1_ClientLuaAppRunRequest_ParamsEntry_fields, *arg);
}

typedef struct {
  size_t bytes, chunks, closed;
  int outcome;
  bool finish, block, finish_block;
} lua_stream_test_t;
static int lua_stream_begin(void *user, int method, gzc_str_t metadata, void **out) {
  (void)method;
  (void)metadata;
  *out = user;
  return GZC_OK;
}
static int lua_stream_write(void *session, const uint8_t *bytes, size_t len) {
  lua_stream_test_t *s = session;
  (void)bytes;
  if (s->block) {
    s->block = false;
    return GZC_ERR_WOULD_BLOCK;
  }
  s->bytes += len;
  s->chunks++;
  return GZC_OK;
}
static int lua_stream_finish(void *session, gzc_rpc_provider_respond_fn respond, void *user) {
  lua_stream_test_t *s = session;
  if (s->finish_block)
    return GZC_ERR_WOULD_BLOCK;
  s->finish = true;
  const uint8_t app[] = {0x0a, 0x0d, 0x0a, 0x04, 'd', 'e', 'm', 'o', 0x12, 0x05, '1', '.', '0', '.', '0'};
  const gzc_rpc_provider_response_t response = {.payload = app, .payload_len = sizeof(app)};
  return respond(user, &response);
}
static void lua_stream_close(void *session, int status) {
  lua_stream_test_t *s = session;
  s->closed++;
  s->outcome = status;
}

static int test_lua_stream(gzc_client_t *client, fake_webrtc_t *fake, lua_stream_test_t *sink) {
  const gzc_platform_t *platform = fake->platform;
  for (int variant = 0; variant < 8; variant++) {
    *sink = (lua_stream_test_t){.block = true, .finish_block = variant == 4};
    gizclaw_rpc_v1_ClientLuaAppInstallStreamRequest metadata = gizclaw_rpc_v1_ClientLuaAppInstallStreamRequest_init_zero;
    metadata.content_length = variant == 6 ? 524288u : variant == 7 ? 524289u
                                                                    : 164484u;
    memset(metadata.sha256, 'a', 64u);
    uint8_t encoded[128];
    pb_ostream_t output = pb_ostream_from_buffer(encoded, sizeof(encoded));
    if (!pb_encode(&output, gizclaw_rpc_v1_ClientLuaAppInstallStreamRequest_fields, &metadata))
      return 1;
    gzc_buf_t request, frames;
    gzc_buf_init(&request);
    gzc_buf_init(&frames);
    if (gzc_rpc_encode_request_envelope(platform, gzc_str_from_cstr("lua-upload"),
                                        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_LUA_APP_INSTALL,
                                        gzc_str_from_parts((const char *)encoded, output.bytes_written), &request) != GZC_OK)
      return 1;
    announce_remote_rpc(fake, 0);
    gzc_buf_reset(&fake->sent);
    if (append_test_frame(platform, &frames, GZC_RPC_FRAME_BINARY, request.data, request.len) != GZC_OK)
      return 1;
    fake->callbacks.on_channel_message(fake->callbacks.userdata, &fake->peer, &fake->remote_channels[0], NULL, frames.data, frames.len, false);
    if (variant == 7) {
      if (gzc_client_poll(client, 0) != GZC_OK)
        return 1;
      gzc_rpc_frame_t frame;
      gzc_rpc_response_t response;
      if (gzc_rpc_frame_decode(fake->sent.data, first_frame_size(&fake->sent), &frame) != GZC_OK ||
          gzc_rpc_decode_response_envelope(gzc_str_from_parts((const char *)frame.data, frame.len), &response) != GZC_OK ||
          expect(response.has_error && response.error.code == gizclaw_rpc_v1_StatusCode_STATUS_CODE_INVALID_ARGUMENT && sink->closed == 0, "reject 512 KiB plus one before begin") != 0)
        return 1;
      gzc_buf_free(&request, platform);
      gzc_buf_free(&frames, platform);
      continue;
    }
    uint8_t chunk[8192] = {0};
    size_t total = variant == 6 ? 524288u : variant == 1                 ? 163000u
                                        : variant == 2                   ? 164485u
                                        : (variant == 3 || variant == 5) ? 8192u
                                                                         : 164484u;
    for (size_t n = 0; n < total;) {
      size_t take = total - n < sizeof(chunk) ? total - n : sizeof(chunk);
      gzc_buf_reset(&frames);
      if (append_test_frame(platform, &frames, GZC_RPC_FRAME_BINARY, chunk, take) != GZC_OK)
        return 1;
      fake->callbacks.on_channel_message(fake->callbacks.userdata, &fake->peer, &fake->remote_channels[0], NULL, frames.data, frames.len, false);
      if (gzc_client_poll(client, 0) != GZC_OK)
        return 1;
      n += take;
    }
    int64_t original_clock = fake->clock->instant_ms;
    if (variant == 3) {
      close_remote_rpc(fake, 0);
    } else if (variant == 5) {
      fake->clock->instant_ms += 120001;
      if (gzc_client_poll(client, 0) != GZC_OK || gzc_client_poll(client, 0) != GZC_OK)
        return 1;
      fake->clock->instant_ms = original_clock;
      if (expect(sink->outcome == GZC_ERR_TIMEOUT, "stream deadline aborts owner") != 0)
        return 1;
    } else {
      gzc_buf_reset(&frames);
      if (append_test_frame(platform, &frames, GZC_RPC_FRAME_EOS, NULL, 0) != GZC_OK)
        return 1;
      fake->callbacks.on_channel_message(fake->callbacks.userdata, &fake->peer, &fake->remote_channels[0], NULL, frames.data, frames.len, false);
      if (gzc_client_poll(client, 0) != GZC_OK)
        return 1;
    }
    if (variant == 4)
      close_remote_rpc(fake, 0);
    if (expect(sink->closed == 1 && sink->finish == (variant == 0 || variant == 6), "stream finish/abort owns cleanup once") != 0)
      return 1;
    if ((variant == 0 || variant == 6) && expect(sink->bytes == metadata.content_length && sink->chunks > 2 && sink->outcome == GZC_OK, "large archive chunks survive WOULD_BLOCK") != 0)
      return 1;
    gzc_buf_free(&request, platform);
    gzc_buf_free(&frames, platform);
  }
  return 0;
}

static int test_lua_app_codec(void) {
  uint8_t wire[2048];
  gizclaw_rpc_v1_ClientLuaAppInstallRequest install = gizclaw_rpc_v1_ClientLuaAppInstallRequest_init_zero;
  const char *source = "https://apps.test/tetris.lua-app.tar.zlib";
  install.url.funcs.encode = encode_metadata_value;
  install.url.arg = (void *)source;
  pb_ostream_t output = pb_ostream_from_buffer(wire, sizeof(wire));
  if (!pb_encode(&output, gizclaw_rpc_v1_ClientLuaAppInstallRequest_fields, &install))
    return 1;
  gizclaw_rpc_v1_ClientLuaAppInstallRequest received = gizclaw_rpc_v1_ClientLuaAppInstallRequest_init_zero;
  metadata_value_t url = {{0}};
  received.url.funcs.decode = decode_metadata_value;
  received.url.arg = &url;
  pb_istream_t input = pb_istream_from_buffer(wire, output.bytes_written);
  if (!pb_decode(&input, gizclaw_rpc_v1_ClientLuaAppInstallRequest_fields, &received) || strcmp(url.value, source) != 0 || received.has_sha256)
    return 1;
  gizclaw_rpc_v1_ClientLuaAppRunRequest run = gizclaw_rpc_v1_ClientLuaAppRunRequest_init_zero;
  gizclaw_rpc_v1_ClientLuaAppRunRequest_ParamsEntry param = gizclaw_rpc_v1_ClientLuaAppRunRequest_ParamsEntry_init_zero;
  strcpy(run.app_id, "tetris");
  strcpy(param.key, "mode");
  strcpy(param.value, "single");
  run.params.funcs.encode = encode_lua_param;
  run.params.arg = &param;
  output = pb_ostream_from_buffer(wire, sizeof(wire));
  if (!pb_encode(&output, gizclaw_rpc_v1_ClientLuaAppRunRequest_fields, &run))
    return 1;
  gizclaw_rpc_v1_ClientLuaAppRunRequest decoded = gizclaw_rpc_v1_ClientLuaAppRunRequest_init_zero;
  gizclaw_rpc_v1_ClientLuaAppRunRequest_ParamsEntry decoded_param = gizclaw_rpc_v1_ClientLuaAppRunRequest_ParamsEntry_init_zero;
  decoded.params.funcs.decode = decode_lua_param;
  decoded.params.arg = &decoded_param;
  input = pb_istream_from_buffer(wire, output.bytes_written);
  if (!pb_decode(&input, gizclaw_rpc_v1_ClientLuaAppRunRequest_fields, &decoded))
    return 1;
  return expect(strcmp(decoded.app_id, "tetris") == 0 && strcmp(decoded_param.key, "mode") == 0 && strcmp(decoded_param.value, "single") == 0, "Lua app launch preserves string parameters");
}

static int test_gnss_reporting_codec(void) {
  const uint8_t expected[] = {0x08, 0x00};
  uint8_t wire[8];
  gizclaw_rpc_v1_ClientGnssReportingSetRequest request =
      gizclaw_rpc_v1_ClientGnssReportingSetRequest_init_zero;
  request.has_enabled = true;
  request.enabled = false;
  pb_ostream_t output = pb_ostream_from_buffer(wire, sizeof(wire));
  if (!pb_encode(&output, gizclaw_rpc_v1_ClientGnssReportingSetRequest_fields, &request) ||
      output.bytes_written != sizeof(expected) ||
      memcmp(wire, expected, sizeof(expected)) != 0)
    return 1;
  gizclaw_rpc_v1_ClientGnssReportingSetRequest decoded =
      gizclaw_rpc_v1_ClientGnssReportingSetRequest_init_zero;
  pb_istream_t input = pb_istream_from_buffer(wire, output.bytes_written);
  if (!pb_decode(&input, gizclaw_rpc_v1_ClientGnssReportingSetRequest_fields, &decoded) ||
      !decoded.has_enabled || decoded.enabled)
    return 1;
  gizclaw_rpc_v1_ClientGnssReportingGetResponse get =
      gizclaw_rpc_v1_ClientGnssReportingGetResponse_init_zero;
  input = pb_istream_from_buffer(expected, sizeof(expected));
  if (!pb_decode(&input, gizclaw_rpc_v1_ClientGnssReportingGetResponse_fields, &get) ||
      !get.has_enabled || get.enabled)
    return 1;
  gizclaw_rpc_v1_ClientGnssReportingSetResponse set =
      gizclaw_rpc_v1_ClientGnssReportingSetResponse_init_zero;
  input = pb_istream_from_buffer(expected, sizeof(expected));
  if (!pb_decode(&input, gizclaw_rpc_v1_ClientGnssReportingSetResponse_fields, &set) ||
      !set.has_enabled || set.enabled)
    return 1;
  input = pb_istream_from_buffer(wire, 0);
  decoded = (gizclaw_rpc_v1_ClientGnssReportingSetRequest)
      gizclaw_rpc_v1_ClientGnssReportingSetRequest_init_zero;
  if (!pb_decode(&input, gizclaw_rpc_v1_ClientGnssReportingSetRequest_fields, &decoded) ||
      decoded.has_enabled)
    return 1;
  return 0;
}

static int test_kv_telemetry(void) {
  gzc_buf_t output;
  gzc_buf_init(&output);
  gzc_telemetry_kv_t entry = {0};
  entry.key = gzc_str_from_cstr("k");
  entry.json_value = gzc_str_from_cstr("null");
  gzc_telemetry_kv_frame_t frame = {0};
  frame.sequence = 7;
  frame.observed_at_unix_ms = 1234;
  frame.entries = &entry;
  frame.entry_count = 1;
  const uint8_t expected[] = {0x08, 0x07, 0x10, 0xd2, 0x09, 0x1a, 0x0c, 0x8a, 0x01, 0x09, 0x0a, 0x01, 0x6b, 0x12, 0x04, 0x6e, 0x75, 0x6c, 0x6c};
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_OK && output.len == sizeof(expected) && memcmp(output.data, expected, sizeof(expected)) == 0, "KV protobuf vector") != 0)
    return 1;
  const char *valid[] = {"null", "false", "0", "1e400", "[null,false,0]", "{\"x\":[null,false,0]}", "\"text\""};
  for (size_t i = 0; i < sizeof(valid) / sizeof(valid[0]); i++) {
    entry.json_value = gzc_str_from_cstr(valid[i]);
    if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_OK, "valid KV JSON") != 0)
      return 1;
  }
  const char *invalid[] = {"", "01", "[1,]", "{\"x\":]}", "{\"x\" 1}", "\"\\q\"", "true false", "[}", "1.", "\"raw\nline\""};
  for (size_t i = 0; i < sizeof(invalid) / sizeof(invalid[0]); i++) {
    entry.json_value = gzc_str_from_cstr(invalid[i]);
    if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_ERR_INVALID_ARGUMENT && output.len == 0, "invalid KV JSON") != 0)
      return 1;
  }
  entry.delete_key = true;
  entry.json_value = gzc_str_from_cstr("");
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_OK, "explicit KV delete") != 0)
    return 1;
  entry.json_value = gzc_str_from_cstr("null");
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_ERR_INVALID_ARGUMENT, "delete differs from null") != 0)
    return 1;
  entry.delete_key = false;
  char text[1026];
  memset(text, 'x', sizeof(text));
  text[0] = '"';
  text[1023] = '"';
  entry.json_value = gzc_str_from_parts(text, 1024);
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_OK, "KV 1024-byte value boundary") != 0)
    return 1;
  text[1023] = 'x';
  text[1024] = '"';
  entry.json_value = gzc_str_from_parts(text, 1025);
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_ERR_INVALID_ARGUMENT, "KV oversized value") != 0)
    return 1;
  text[1023] = '"';
  entry.json_value = gzc_str_from_parts(text, 1024);
  gzc_telemetry_kv_t batch[17];
  for (size_t i = 0; i < 17; i++)
    batch[i] = entry;
  frame.entries = batch;
  frame.entry_count = 4;
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_ERR_INVALID_ARGUMENT && output.len == 0, "KV complete frame byte cap") != 0)
    return 1;
  for (size_t i = 0; i < 17; i++)
    batch[i].json_value = gzc_str_from_cstr("0");
  frame.entry_count = 16;
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_OK, "KV 16-entry boundary") != 0)
    return 1;
  frame.entry_count = 17;
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_ERR_INVALID_ARGUMENT, "KV entry cap") != 0)
    return 1;
  char nested[1024];
  memset(nested, '[', sizeof(nested));
  frame.entries = &entry;
  frame.entry_count = 1;
  entry.json_value = gzc_str_from_parts(nested, sizeof(nested));
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_ERR_INVALID_ARGUMENT, "bounded malformed JSON nesting") != 0)
    return 1;
  memset(nested + 512, ']', 512);
  if (expect(gzc_telemetry_encode_kv_frame(&frame, NULL, &output) == GZC_OK, "deepest bounded valid JSON") != 0)
    return 1;
  gzc_buf_free(&output, gzc_default_platform());
  return 0;
}

static int test_management_presence_codec(void) {
  uint8_t bytes[512];
  gizclaw_rpc_v1_ClientManagementPasswordResetResponse reset = gizclaw_rpc_v1_ClientManagementPasswordResetResponse_init_zero;
  reset.has_is_set = true;
  reset.is_set = false;
  pb_ostream_t out = pb_ostream_from_buffer(bytes, sizeof(bytes));
  if (expect(pb_encode(&out, gizclaw_rpc_v1_ClientManagementPasswordResetResponse_fields, &reset), "encode password reset false") != 0)
    return 1;
  gizclaw_rpc_v1_ClientManagementPasswordResetResponse decoded = gizclaw_rpc_v1_ClientManagementPasswordResetResponse_init_zero;
  pb_istream_t in = pb_istream_from_buffer(bytes, out.bytes_written);
  if (expect(pb_decode(&in, gizclaw_rpc_v1_ClientManagementPasswordResetResponse_fields, &decoded) && decoded.has_is_set && !decoded.is_set, "decode password reset false presence") != 0)
    return 1;
  gizclaw_rpc_v1_DeviceFeature feature = gizclaw_rpc_v1_DeviceFeature_init_zero;
  memcpy(feature.id, "camera", 7);
  memcpy(feature.display_name, "Camera", 7);
  feature.has_enabled = true;
  feature.enabled = false;
  feature.has_writable = true;
  feature.writable = true;
  out = pb_ostream_from_buffer(bytes, sizeof(bytes));
  if (expect(pb_encode(&out, gizclaw_rpc_v1_DeviceFeature_fields, &feature), "encode declared feature") != 0)
    return 1;
  gizclaw_rpc_v1_DeviceFeature read = gizclaw_rpc_v1_DeviceFeature_init_zero;
  in = pb_istream_from_buffer(bytes, out.bytes_written);
  if (expect(pb_decode(&in, gizclaw_rpc_v1_DeviceFeature_fields, &read) && read.has_enabled && !read.enabled && read.has_writable && read.writable, "decode feature false presence") != 0)
    return 1;
  return 0;
}

typedef struct {
  gzc_client_t *client;
  fake_webrtc_t *fake;
  int ready_poll[GZC_RPC_MAX_INBOUND_CHANNELS];
  int calls[GZC_RPC_MAX_INBOUND_CHANNELS];
  int observed[GZC_RPC_MAX_INBOUND_CHANNELS];
  bool error[GZC_RPC_MAX_INBOUND_CHANNELS];
  bool respond_then_block;
  bool invalid_identity;
} deferred_provider_test_t;

static size_t deferred_provider_slot(deferred_provider_test_t *provider) {
  gzc_rtc_channel_t *channel = gzc_client_rpc_provider_channel(provider->client);
  for (size_t i = 0; i < GZC_RPC_MAX_INBOUND_CHANNELS; i++) {
    if (channel == &provider->fake->remote_channels[i])
      return i;
  }
  provider->invalid_identity = true;
  return GZC_RPC_MAX_INBOUND_CHANNELS;
}

static void deferred_provider_observer(
    void *userdata, int method, gizclaw_rpc_v1_ClientTool tool) {
  deferred_provider_test_t *provider = userdata;
  size_t slot = deferred_provider_slot(provider);
  if (slot == GZC_RPC_MAX_INBOUND_CHANNELS)
    return;
  if (tool != (method == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_INVOKE
                   ? gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_INFO_GET
                   : gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_UNSPECIFIED))
    provider->invalid_identity = true;
  provider->observed[slot]++;
}

static int deferred_provider_reply(
    void *userdata, int method, gzc_str_t payload,
    gzc_rpc_provider_respond_fn respond, void *respond_userdata) {
  deferred_provider_test_t *provider = userdata;
  (void)method;
  size_t slot = deferred_provider_slot(provider);
  if (slot == GZC_RPC_MAX_INBOUND_CHANNELS || payload.len != 0u)
    return GZC_ERR_RPC;
  provider->calls[slot]++;
  if (provider->fake->poll_count < provider->ready_poll[slot])
    return GZC_ERR_WOULD_BLOCK;
  uint8_t bytes[] = {0x0a, 0x00};
  const gzc_rpc_provider_response_t response = {
      .payload = bytes,
      .payload_len = sizeof(bytes),
      .has_error = provider->error[slot],
      .error_code = gizclaw_rpc_v1_StatusCode_STATUS_CODE_PERMISSION_DENIED,
      .error_message = {.data = "provider denied", .len = 15u},
  };
  int rc = respond(respond_userdata, &response);
  memset(bytes, 0xff, sizeof(bytes));
  return rc == GZC_OK && provider->respond_then_block ? GZC_ERR_WOULD_BLOCK : rc;
}

static int deferred_tool_reply(
    void *userdata, gzc_str_t payload,
    gzc_rpc_provider_respond_fn respond, void *respond_userdata) {
  return deferred_provider_reply(userdata, 0, payload, respond, respond_userdata);
}

static int start_deferred_provider_request(
    fake_webrtc_t *fake, size_t slot, const char *id,
    gizclaw_rpc_v1_RpcMethod method, bool continuation) {
  gzc_buf_t params = {0}, request = {0}, frames = {0};
  const gzc_platform_t *platform = fake->platform;
  int rc = GZC_OK;
  if (method == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_INVOKE)
    rc = append_test_proto_varint(platform, &params, 1,
                                  gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_INFO_GET);
  if (rc == GZC_OK)
    rc = gzc_rpc_encode_request_envelope(
        platform, gzc_str_from_cstr(id), method,
        gzc_str_from_parts((const char *)params.data, params.len), &request);
  if (rc == GZC_OK)
    rc = append_test_frame(platform, &frames,
                           continuation ? GZC_RPC_FRAME_TEXT : GZC_RPC_FRAME_BINARY,
                           request.data, request.len);
  if (rc == GZC_OK)
    rc = append_test_frame(platform, &frames, GZC_RPC_FRAME_EOS, NULL, 0);
  if (rc == GZC_OK) {
    gzc_buf_reset(&fake->remote_sent[slot]);
    announce_remote_rpc(fake, slot);
    fake->callbacks.on_channel_message(
        fake->callbacks.userdata, &fake->peer, &fake->remote_channels[slot],
        NULL, frames.data, frames.len, false);
  }
  gzc_buf_free(&params, platform);
  gzc_buf_free(&request, platform);
  gzc_buf_free(&frames, platform);
  return rc;
}

static int expect_deferred_provider_reply(
    fake_webrtc_t *fake, size_t slot, const char *id, bool tool, int error_code) {
  const gzc_buf_t *bytes = &fake->remote_sent[slot];
  size_t envelope_size = first_frame_size(bytes);
  gzc_rpc_frame_t frame;
  gzc_rpc_response_t response;
  int rc = gzc_rpc_frame_decode(bytes->data, envelope_size, &frame);
  if (rc == GZC_OK)
    rc = gzc_rpc_decode_response_envelope(
        gzc_str_from_parts((const char *)frame.data, frame.len), &response);
  if (expect(rc == GZC_OK && str_eq_cstr(response.id, id) &&
                 response.has_error == (error_code != 0),
             "deferred reply preserves request identity and status") != 0)
    return 1;
  const uint8_t expected[] = {0x0a, 0x02, 0x0a, 0x00};
  if (error_code != 0) {
    if (expect(response.error.code == error_code,
               "deferred reply preserves provider error") != 0)
      return 1;
  } else if (expect(response.result_payload.len == (tool ? 4u : 2u) &&
                        memcmp(response.result_payload.data,
                               expected + (tool ? 0u : 2u),
                               response.result_payload.len) == 0,
                    "deferred reply wraps and copies borrowed provider bytes") != 0) {
    return 1;
  }
  if (expect(bytes->len == envelope_size + 4u &&
                 gzc_rpc_frame_decode(bytes->data + envelope_size, 4u, &frame) == GZC_OK &&
                 frame.type == GZC_RPC_FRAME_EOS,
             "deferred reply emits exactly one response and EOS") != 0)
    return 1;
  return 0;
}

static int test_deferred_providers(
    const gzc_client_config_t *base, const gzc_webrtc_media_vtable_t *media) {
  fake_webrtc_t *previous_fake = global_fake_webrtc;
  gzc_buf_t replies[GZC_RPC_MAX_INBOUND_CHANNELS + 1u] = {0};
  fake_webrtc_t fake = {
      .platform = base->platform,
      .clock = base->platform->userdata,
      .drain_on_poll = true,
      .emit_low_event = true,
      .remote_sent = replies,
  };
  fake_http_t fake_http = {.platform = base->platform};
  gzc_webrtc_vtable_t webrtc = *base->webrtc;
  webrtc.userdata = &fake;
  gzc_http_vtable_t http = *base->http;
  http.userdata = &fake_http;
  deferred_provider_test_t provider = {.fake = &fake};
  const gzc_tool_handler_t handler = {
      .tool = gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_INFO_GET,
      .handler = deferred_tool_reply,
      .userdata = &provider,
  };
  gzc_client_config_t config = *base;
  config.server_endpoint = gzc_str_from_cstr("http://example.invalid:9820");
  config.cipher_mode = GZC_CIPHER_PLAINTEXT;
  config.webrtc = &webrtc;
  config.http = &http;
  config.mhs_read = deferred_provider_reply;
  config.mhs_write = deferred_provider_reply;
  config.mhs_userdata = &provider;
  config.tool_handlers = &handler;
  config.tool_handler_count = 1u;
  config.rpc_observer = deferred_provider_observer;
  config.rpc_observer_userdata = &provider;
  config.lua_app_install = NULL;
  gzc_client_t *client = NULL;
  int result = 1;
  if (gzc_client_create(&config, &client) != GZC_OK ||
      gzc_client_set_webrtc_media(client, media) != GZC_OK ||
      gzc_client_set_peer_add_ice_server(client, test_peer_add_ice_server) != GZC_OK)
    goto done;
  fake.client = client;
  provider.client = client;
  if (gzc_client_connect(client) != GZC_OK ||
      expect(gzc_client_rpc_provider_channel(NULL) == NULL &&
                 gzc_client_rpc_provider_channel(client) == NULL,
             "provider channel is absent outside inbound dispatch") != 0)
    goto done;

  const gizclaw_rpc_v1_RpcMethod methods[] = {
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_INVOKE,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_WRITE,
  };
  for (size_t method = 0; method < sizeof(methods) / sizeof(methods[0]); method++) {
    for (int error = 0; error < 2; error++) {
      provider.calls[0] = provider.observed[0] = 0;
      provider.ready_poll[0] = fake.poll_count + 3;
      provider.error[0] = error != 0;
      int closes = fake.close_count;
      if (start_deferred_provider_request(&fake, 0, "pending", methods[method], error != 0) != GZC_OK ||
          expect(provider.calls[0] == 1 && provider.observed[0] == 1 &&
                     replies[0].len == 0u && fake.close_count == closes &&
                     gzc_client_rpc_provider_channel(client) == NULL,
                 "unary provider defers without responding or closing") != 0)
        goto done;
      for (int attempt = 0; attempt < 2; attempt++) {
        int polls = fake.poll_count;
        if (gzc_client_poll(client, -1) != GZC_OK ||
            expect(fake.poll_count == polls + 1 && fake.last_poll_timeout_ms == 0 &&
                       provider.calls[0] == attempt + 2 && provider.observed[0] == 1 &&
                       replies[0].len == 0u && fake.close_count == closes &&
                       gzc_client_rpc_provider_channel(client) == NULL,
                   "pending provider retries once per poll without blocking backend") != 0)
          goto done;
      }
      if (gzc_client_poll(client, -1) != GZC_OK ||
          expect_deferred_provider_reply(
              &fake, 0, "pending", method == 0,
              error ? gizclaw_rpc_v1_StatusCode_STATUS_CODE_PERMISSION_DENIED : 0) != 0 ||
          expect(provider.calls[0] == 4 && provider.observed[0] == 1 &&
                     fake.close_count == closes + 1 && !provider.invalid_identity &&
                     gzc_client_rpc_provider_channel(client) == NULL,
                 "deferred success and error complete once with stable channel identity") != 0)
        goto done;
    }
  }
  provider.error[0] = false;

  /* Identical calls complete in reverse order on independent request channels. */
  provider.calls[0] = provider.calls[1] = 0;
  provider.observed[0] = provider.observed[1] = 0;
  provider.ready_poll[0] = fake.poll_count + 3;
  provider.ready_poll[1] = fake.poll_count + 1;
  int closes = fake.close_count;
  if (start_deferred_provider_request(&fake, 0, "slow", methods[0], false) != GZC_OK ||
      start_deferred_provider_request(&fake, 1, "fast", methods[0], false) != GZC_OK ||
      gzc_client_poll(client, -1) != GZC_OK ||
      expect_deferred_provider_reply(&fake, 1, "fast", true, 0) != 0 ||
      expect(replies[0].len == 0u && provider.calls[0] == 2 &&
                 provider.calls[1] == 2 && fake.close_count == closes + 1,
             "a pending tool does not block another request") != 0 ||
      gzc_client_poll(client, -1) != GZC_OK ||
      gzc_client_poll(client, -1) != GZC_OK ||
      expect_deferred_provider_reply(&fake, 0, "slow", true, 0) != 0 ||
      expect(provider.calls[0] == 4 && provider.calls[1] == 2 &&
                 provider.observed[0] == 1 && provider.observed[1] == 1 &&
                 fake.close_count == closes + 2 && !provider.invalid_identity,
             "concurrent tools retain independent identity and notify once each") != 0)
    goto done;

  const gzc_rtc_channel_state_t cancellations[] = {
      GZC_RTC_CHANNEL_CLOSED,
      GZC_RTC_CHANNEL_ERROR,
  };
  for (size_t i = 0; i < sizeof(cancellations) / sizeof(cancellations[0]); i++) {
    provider.calls[0] = provider.observed[0] = 0;
    provider.ready_poll[0] = fake.poll_count + 1000;
    closes = fake.close_count;
    if (start_deferred_provider_request(&fake, 0, "cancel", methods[0], false) != GZC_OK)
      goto done;
    fake.close_channel_on_poll = &fake.remote_channels[0];
    fake.close_channel_state_on_poll = cancellations[i];
    if (gzc_client_poll(client, -1) != GZC_OK ||
        gzc_client_poll(client, 0) != GZC_OK ||
        expect(provider.calls[0] == 1 && provider.observed[0] == 1 &&
                   replies[0].len == 0u && fake.close_count == closes &&
                   fake.stale_close_count == 0 &&
                   gzc_client_rpc_provider_channel(client) == NULL,
               "backend cancellation stops deferred retries without stale channel close") != 0)
      goto done;
    provider.ready_poll[0] = 0;
    if (start_deferred_provider_request(&fake, 0, "reuse", methods[0], false) != GZC_OK ||
        gzc_client_poll(client, 0) != GZC_OK ||
        expect_deferred_provider_reply(&fake, 0, "reuse", true, 0) != 0 ||
        expect(provider.calls[0] == 2 && provider.observed[0] == 2 &&
                   fake.close_count == closes + 1,
               "cancelled request releases its slot for a fresh exchange") != 0)
      goto done;
  }

  provider.calls[0] = provider.observed[0] = 0;
  provider.respond_then_block = true;
  closes = fake.close_count;
  if (start_deferred_provider_request(&fake, 0, "invalid-pending", methods[0], false) != GZC_OK ||
      gzc_client_poll(client, 0) != GZC_OK ||
      expect_deferred_provider_reply(
          &fake, 0, "invalid-pending", true,
          gizclaw_rpc_v1_StatusCode_STATUS_CODE_INTERNAL) != 0 ||
      expect(provider.calls[0] == 1 && provider.observed[0] == 1 &&
                 fake.close_count == closes + 1,
             "responding before WOULD_BLOCK fails once instead of replaying work") != 0)
    goto done;
  provider.respond_then_block = false;

  provider.calls[0] = provider.calls[1] = 0;
  provider.ready_poll[0] = provider.ready_poll[1] = fake.poll_count + 1000;
  if (start_deferred_provider_request(&fake, 0, "shutdown-a", methods[0], false) != GZC_OK ||
      start_deferred_provider_request(&fake, 1, "shutdown-b", methods[0], false) != GZC_OK ||
      gzc_client_close(client) != GZC_OK)
    goto done;
  closes = fake.close_count;
  if (expect(gzc_client_poll(client, 0) == GZC_ERR_CLOSED &&
                 gzc_client_close(client) == GZC_OK && fake.close_count == closes &&
                 provider.calls[0] == 1 && provider.calls[1] == 1 &&
                 replies[0].len == 0u && replies[1].len == 0u &&
                 fake.stale_close_count == 0 && !provider.invalid_identity &&
                 gzc_client_rpc_provider_channel(client) == NULL,
             "client shutdown stops pending providers and releases channels once") != 0)
    goto done;
  result = 0;

done:
  gzc_client_destroy(client);
  gzc_buf_free(&fake.sent, fake.platform);
  gzc_buf_free(&fake.outgoing, fake.platform);
  gzc_buf_free(&fake.native_sent, fake.platform);
  gzc_buf_free(&fake.opus_sent, fake.platform);
  for (size_t i = 0; i < GZC_RPC_MAX_INBOUND_CHANNELS + 1u; i++)
    gzc_buf_free(&replies[i], fake.platform);
  global_fake_webrtc = previous_fake;
  return result;
}

int main(void) {
  if (test_management_presence_codec() != 0)
    return 1;
  if (test_kv_telemetry() != 0)
    return 1;
  if (expect(test_workspace_list_system_filter() == 0,
             "workspace list preserves omitted, false and true system") != 0)
    return 1;
  if (test_gnss_reporting_codec() != 0)
    return 1;
  if (test_lua_app_codec() != 0)
    return 1;
  if (test_model_service_tier() != 0)
    return 1;
  if (test_mhs_codec() != 0)
    return 1;

  if (test_firmware_version() != 0 || test_firmware_metadata() != 0) {
    return 1;
  }
  if (expect(test_peer_event_golden_vectors() == 0,
             "all Peer Event golden vectors match Nanopb") != 0 ||
      test_json_ascii_classification() != 0) {
    return 1;
  }
  fake_clock_t clock = {
      .instant_ms = 1000,
      .unix_ms = INT64_C(1700000000000),
      .instant_step_ms = 0,
  };
  gzc_platform_t test_platform = *gzc_default_platform();
  test_platform.userdata = &clock;
  test_platform.malloc = test_malloc;
  test_platform.realloc = test_realloc;
  test_platform.time_instant_ms = test_time_instant_ms;
  test_platform.time_unix_ms = test_time_unix_ms;
  const gzc_platform_t *platform = &test_platform;
  fake_webrtc_t fake_webrtc;
  memset(&fake_webrtc, 0, sizeof(fake_webrtc));
  fake_webrtc.platform = platform;
  fake_webrtc.clock = &clock;
  fake_webrtc.drain_on_poll = true;
  fake_webrtc.emit_low_event = true;
  gzc_buf_init(&fake_webrtc.sent);
  gzc_buf_init(&fake_webrtc.outgoing);
  gzc_buf_init(&fake_webrtc.native_sent);
  gzc_buf_init(&fake_webrtc.opus_sent);

  fake_http_t fake_http;
  memset(&fake_http, 0, sizeof(fake_http));
  fake_http.platform = platform;

  fake_crypto_t fake_crypto;
  memset(&fake_crypto, 0, sizeof(fake_crypto));
  fake_crypto.platform = platform;

  gzc_key_t roundtrip_key;
  int rc = gzc_key_from_text(gzc_str_from_cstr(" 7gyGAp71YXQRoxmFBaHxofQXAipvgHyBKPyxmdSJxyvz\n"), &roundtrip_key);
  if (expect(rc == GZC_OK, "key from text") != 0) {
    return 1;
  }
  char roundtrip_text[GZC_KEY_TEXT_CAP];
  size_t roundtrip_text_len = 0;
  rc = gzc_key_to_text(&roundtrip_key, roundtrip_text, sizeof(roundtrip_text), &roundtrip_text_len);
  if (expect(rc == GZC_OK && roundtrip_text_len == strlen("7gyGAp71YXQRoxmFBaHxofQXAipvgHyBKPyxmdSJxyvz") &&
                 strcmp(roundtrip_text, "7gyGAp71YXQRoxmFBaHxofQXAipvgHyBKPyxmdSJxyvz") == 0,
             "key to text") != 0) {
    return 1;
  }

  gzc_platform_crypto_t crypto;
  memset(&crypto, 0, sizeof(crypto));
  crypto.userdata = &fake_crypto;
  crypto.keypair_from_private = test_keypair_from_private;
  crypto.dh = test_dh;
  crypto.hkdf_sha256 = test_hkdf_sha256;
  crypto.aead_seal = test_aead_copy;
  crypto.aead_open = test_aead_copy;
  if (test_admission_signaling(platform, &crypto) != 0)
    return 1;

  gzc_webrtc_vtable_t webrtc;
  memset(&webrtc, 0, sizeof(webrtc));
  webrtc.userdata = &fake_webrtc;
  webrtc.peer_create = test_peer_create;
  webrtc.peer_start_offer = test_peer_start_offer;
  webrtc.peer_set_remote_sdp = test_peer_set_remote_sdp;
  webrtc.peer_create_data_channel = test_peer_create_data_channel;
  webrtc.peer_poll = test_peer_poll;
  webrtc.channel_send = test_channel_send;
  webrtc.channel_buffered_amount = test_channel_buffered_amount;
  webrtc.channel_set_buffered_amount_low_threshold =
      test_channel_set_buffered_amount_low_threshold;
  webrtc.channel_close = fake_channel_close;
  webrtc.peer_close = fake_peer_close;
  gzc_webrtc_media_vtable_t media;
  memset(&media, 0, sizeof(media));
  media.struct_size = sizeof(media);
  media.peer_set_opus_frame_callback = test_peer_set_opus_frame_callback;
  media.peer_send_opus = test_peer_send_opus;

  gzc_http_vtable_t http;
  memset(&http, 0, sizeof(http));
  http.userdata = &fake_http;
  http.request = test_http_request;
  http.response_free = test_http_response_free;

  gzc_client_config_t config;
  memset(&config, 0, sizeof(config));
  config.server_endpoint = gzc_str_from_cstr("http://example.invalid:9820");
  config.private_key = gzc_str_from_cstr("7gyGAp71YXQRoxmFBaHxofQXAipvgHyBKPyxmdSJxyvz");
  config.platform = platform;
  config.crypto = &crypto;
  config.http = &http;
  config.webrtc = &webrtc;
  config.cipher_mode = GZC_CIPHER_PLAINTEXT;
  config.connect_timeout_ms = 1000;
  config.write_timeout_ms = 1000;
  fake_rpc_provider_t rpc_provider;
  memset(&rpc_provider, 0, sizeof(rpc_provider));
  config.mhs_read = test_rpc_provider;
  config.mhs_write = test_rpc_provider;
  config.mhs_userdata = &rpc_provider;
  fake_tool_handler_t tool_providers[27];
  gzc_tool_handler_t tool_handlers[27];
  size_t installed_count = 0u;
  for (int tool = 1; tool <= 21; tool++) {
    if (tool == gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_WIFI_SCAN)
      continue;
    tool_providers[tool - 1].provider = &rpc_provider;
    tool_providers[tool - 1].tool = (gizclaw_rpc_v1_ClientTool)tool;
    tool_handlers[installed_count++] = (gzc_tool_handler_t){
        .tool = (gizclaw_rpc_v1_ClientTool)tool,
        .handler = test_tool_handler,
        .userdata = &tool_providers[tool - 1],
    };
  }
  tool_providers[26] = (fake_tool_handler_t){.provider = &rpc_provider, .tool = gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_LUA_APP_UNINSTALL};
  tool_handlers[installed_count++] = (gzc_tool_handler_t){.tool = gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_LUA_APP_UNINSTALL, .handler = test_tool_handler, .userdata = &tool_providers[26]};
  config.tool_handlers = tool_handlers;
  config.tool_handler_count = installed_count;
  lua_stream_test_t lua_stream = {0};
  gzc_rpc_stream_provider_t lua_provider = {.userdata = &lua_stream, .begin = lua_stream_begin, .write = lua_stream_write, .finish = lua_stream_finish, .close = lua_stream_close};
  config.lua_app_install = &lua_provider;

  gzc_client_t *client = NULL;
  gzc_client_config_t invalid_config = config;
  invalid_config.write_timeout_ms = 0;
  rc = gzc_client_create(&invalid_config, &client);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT && client == NULL,
             "write timeout is required") != 0) {
    return 1;
  }
  invalid_config = config;
  invalid_config.service_write_high_water_bytes = GZC_SERVICE_WRITE_CHUNK_SIZE - 1;
  invalid_config.service_write_low_water_bytes = 1;
  rc = gzc_client_create(&invalid_config, &client);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT && client == NULL,
             "high water covers one service chunk") != 0) {
    return 1;
  }
  gzc_webrtc_vtable_t incomplete_webrtc = webrtc;
  incomplete_webrtc.channel_buffered_amount = NULL;
  invalid_config = config;
  invalid_config.webrtc = &incomplete_webrtc;
  rc = gzc_client_create(&invalid_config, &client);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT && client == NULL,
             "flow-control callbacks are supplied as a pair") != 0) {
    return 1;
  }
  gzc_webrtc_vtable_t backpressure_webrtc = webrtc;
  backpressure_webrtc.channel_buffered_amount = NULL;
  backpressure_webrtc.channel_set_buffered_amount_low_threshold = NULL;
  gzc_client_t *backpressure_client = NULL;
  invalid_config = config;
  invalid_config.webrtc = &backpressure_webrtc;
  rc = gzc_client_create(&invalid_config, &backpressure_client);
  if (expect(rc == GZC_OK && backpressure_client != NULL,
             "send backpressure can replace buffered-amount callbacks") != 0) {
    return 1;
  }
  gzc_client_destroy(backpressure_client);
  gzc_platform_t platform_without_instant = *platform;
  platform_without_instant.time_instant_ms = NULL;
  invalid_config = config;
  invalid_config.platform = &platform_without_instant;
  rc = gzc_client_create(&invalid_config, &client);
  if (expect(rc == GZC_ERR_UNSUPPORTED && client == NULL,
             "monotonic instant clock is required") != 0) {
    return 1;
  }
  if (expect(GZC_ERR_CHANNEL_LIMIT == -12,
             "channel-limit status value") != 0 ||
      expect(strcmp(gzc_status_string(GZC_ERR_CHANNEL_LIMIT),
                    "data channel limit reached") == 0,
             "channel-limit status string") != 0 ||
      expect(GZC_ERR_BUFFER_TOO_SMALL == -13,
             "buffer-too-small status value") != 0 ||
      expect(strcmp(gzc_status_string(GZC_ERR_BUFFER_TOO_SMALL),
                    "buffer too small") == 0,
             "buffer-too-small status string") != 0) {
    return 1;
  }
  static const char *const rejected_server_endpoints[] = {
      "",
      "ftp://example.invalid:9820",
      "http:",
      "https:",
      "mailto:device@example.invalid",
      "http://",
      "http://example.invalid:9820?probe=1",
      "http://example.invalid:9820#fragment",
      "http://user@example.invalid:9820",
      "http://example.invalid:9820//double",
      "example.invalid:",
      "example.invalid:port",
      "example.invalid:998877",
      ":9820",
      "[::1:9820",
      "[]:9820",
      "[not-an-ip]",
      "[:::]:9820",
      "[1:2:3:4:5:6:7]",
      "[1:2:3:4:5:6:7:8:9]",
      "[12345::1]",
      "[::1%eth0]",
      "[::ffff:999.1.1.1]",
      "[::g]",
      "example.invalid:98\xb2",
  };
  for (size_t i = 0; i < sizeof(rejected_server_endpoints) / sizeof(rejected_server_endpoints[0]); i++) {
    invalid_config = config;
    invalid_config.server_endpoint = gzc_str_from_cstr(rejected_server_endpoints[i]);
    rc = gzc_client_create(&invalid_config, &client);
    if (expect(rc == GZC_ERR_INVALID_ARGUMENT && client == NULL,
               "server URL must be an absolute http or https URL") != 0) {
      return 1;
    }
  }
  static const char *const accepted_server_endpoints[] = {
      "example.invalid:9820",
      "example.invalid",
      "[::1]:9820",
      "[::]",
      "[1:2:3:4:5:6:7:8]",
      "[::ffff:192.168.1.10]:9820",
      "[2001:DB8::AB]:9820",
      "http://example.invalid:9820",
      "https://ap.gizclaw.com",
      "https://ap.gizclaw.com/",
      "https://ap.gizclaw.com/prefix",
  };
  for (size_t i = 0; i < sizeof(accepted_server_endpoints) / sizeof(accepted_server_endpoints[0]); i++) {
    gzc_client_t *url_client = NULL;
    invalid_config = config;
    invalid_config.server_endpoint = gzc_str_from_cstr(accepted_server_endpoints[i]);
    rc = gzc_client_create(&invalid_config, &url_client);
    if (expect(rc == GZC_OK && url_client != NULL,
               "http, https and bare host:port server URLs are accepted") != 0) {
      return 1;
    }
    gzc_client_destroy(url_client);
  }
  /*
   * The authority validator classifies digits and hex digits without
   * <ctype.h>. Drive every byte value through the port and hextet paths and
   * compare acceptance against the C locale classifiers.
   */
  for (unsigned byte = 0; byte < 256u; byte++) {
    const char value = (char)byte;
    char port_endpoint[] = {'h', ':', value};
    char hextet_endpoint[] = {'[', ':', ':', value, ']'};
    gzc_client_t *byte_client = NULL;
    invalid_config = config;
    invalid_config.server_endpoint =
        gzc_str_from_parts(port_endpoint, sizeof(port_endpoint));
    rc = gzc_client_create(&invalid_config, &byte_client);
    if (expect((rc == GZC_OK) == (isdigit((unsigned char)value) != 0),
               "port digits match the C locale classification") != 0) {
      return 1;
    }
    gzc_client_destroy(byte_client);
    byte_client = NULL;
    invalid_config = config;
    invalid_config.server_endpoint =
        gzc_str_from_parts(hextet_endpoint, sizeof(hextet_endpoint));
    rc = gzc_client_create(&invalid_config, &byte_client);
    if (expect((rc == GZC_OK) == (isxdigit((unsigned char)value) != 0),
               "IPv6 hextet digits match the C locale classification") != 0) {
      return 1;
    }
    gzc_client_destroy(byte_client);
  }
  invalid_config = config;
  invalid_config.tool_handler_count = 0u;
  rc = gzc_client_create(&invalid_config, &client);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT && client == NULL,
             "Tool handlers require a non-empty registration array") != 0) {
    return 1;
  }
  gzc_client_config_t admission_config = config;
  admission_config.cipher_mode = GZC_CIPHER_CHACHA20_POLY1305;
  rc = gzc_client_create(&admission_config, &client);
  if (expect(rc == GZC_OK, "client create") != 0) {
    return 1;
  }
  {
    char display_id[] = "display.main";
    gzc_mhs_capability_t capabilities[sizeof(mhs_discovery_expected) /
                                      sizeof(mhs_discovery_expected[0])];
    memcpy(capabilities, mhs_discovery_expected, sizeof(capabilities));
    capabilities[0].id = display_id;
    if (expect(gzc_client_set_mhs_capabilities(client, capabilities,
                                               sizeof(capabilities) / sizeof(capabilities[0])) == GZC_OK,
               "register display, LED, and speaker MHS capabilities before connect") != 0) {
      return 1;
    }
    display_id[0] = 'x';
    capabilities[1].id = display_id;
    const gzc_mhs_capability_t out_of_scope[] = {
        {"wifi.main", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_WIFI, NULL, 0u},
        {"display.main", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_DISPLAY, volume_fields, 1u},
        {"led..status", gizclaw_rpc_v1_ClientHwd_CLIENT_HWD_LED, brightness_fields, 1u},
    };
    if (expect(gzc_client_set_mhs_capabilities(client, capabilities, 2u) ==
                   GZC_ERR_INVALID_ARGUMENT,
               "reject duplicate MHS instance IDs") != 0) {
      return 1;
    }
    for (size_t i = 0; i < sizeof(out_of_scope) / sizeof(out_of_scope[0]); ++i) {
      if (expect(gzc_client_set_mhs_capabilities(client, &out_of_scope[i], 1u) ==
                     GZC_ERR_INVALID_ARGUMENT,
                 "reject invalid ID, HWD, or write field") != 0) {
        return 1;
      }
    }
  }
  giznet_v1_AdmissionCredential admission = giznet_v1_AdmissionCredential_init_zero;
  if (gzc_registration_token_credential(gzc_str_from_cstr("token"), &admission) != GZC_OK)
    return 1;
  if (expect(gzc_client_set_admission_credential(client, &admission) == GZC_OK,
             "client admission setter copies fields") != 0)
    return 1;
  fail_next_realloc = true;
  if (expect(gzc_client_set_admission_credential(client, &admission) == GZC_ERR_NO_MEMORY && !fail_next_realloc,
             "failed setter preserves previous credential") != 0)
    return 1;
  giznet_v1_AdmissionCredential invalid_admission = giznet_v1_AdmissionCredential_init_zero;
  memset(invalid_admission.value, 'x', sizeof(invalid_admission.value));
  if (expect(gzc_client_set_admission_credential(NULL, &admission) == GZC_ERR_INVALID_ARGUMENT,
             "setter rejects invalid client") != 0 ||
      expect(gzc_client_set_admission_credential(client, &invalid_admission) == GZC_ERR_INVALID_ARGUMENT,
             "setter bounds credential strings") != 0 ||
      expect(gzc_client_set_admission_credential(client, NULL) == GZC_OK,
             "setter clears credential") != 0)
    return 1;
  giznet_v1_AdmissionCredential copied_admission = admission;
  if (expect(gzc_client_set_admission_credential(client, &copied_admission) == GZC_OK,
             "setter accepts replacement") != 0)
    return 1;
  copied_admission.value[1] = 'x';
  fake_http.expect_admission = true;
  rc = gzc_client_set_opus_rx_capacity(client, 0u);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject an empty Opus receive ring") != 0) {
    return 1;
  }
  rc = gzc_client_set_opus_rx_capacity(client, 32u);
  if (expect(rc == GZC_OK,
             "configure a smaller Opus receive ring") != 0) {
    return 1;
  }
  rc = gzc_client_set_opus_rx_capacity(
      client, GZC_OPUS_RX_CAPACITY_DEFAULT);
  if (expect(rc == GZC_OK && GZC_OPUS_RX_CAPACITY_DEFAULT == 64u,
             "restore the 64-packet default Opus receive ring") != 0) {
    return 1;
  }
  fake_webrtc.client = client;
  rc = gzc_client_connect(client);
  if (expect(
          rc == GZC_ERR_UNSUPPORTED &&
              fake_webrtc.create_channel_count == 0,
          "connect rejects a backend without mandatory Opus media") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  gzc_webrtc_media_vtable_t incomplete_media = media;
  incomplete_media.peer_send_opus = NULL;
  rc = gzc_client_set_webrtc_media(client, &incomplete_media);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject incomplete media extension") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  gzc_webrtc_media_vtable_t truncated_media = media;
  truncated_media.struct_size =
      offsetof(gzc_webrtc_media_vtable_t, peer_send_opus);
  rc = gzc_client_set_webrtc_media(client, &truncated_media);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject truncated media extension") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  struct {
    gzc_webrtc_media_vtable_t v1;
    void *future;
  } extended_media;
  memset(&extended_media, 0, sizeof(extended_media));
  extended_media.v1 = media;
  extended_media.v1.struct_size = sizeof(extended_media);
  rc = gzc_client_set_webrtc_media(client, &extended_media.v1);
  if (expect(rc == GZC_OK, "accept larger media extension") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  rc = gzc_client_set_webrtc_media(client, &media);
  if (expect(rc == GZC_OK, "register Opus media extension") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  rc = gzc_client_set_webrtc_media(client, NULL);
  if (expect(rc == GZC_OK, "clear Opus media extension") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  rc = gzc_client_set_webrtc_media(client, &media);
  if (expect(rc == GZC_OK, "replace Opus media extension") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  rc = gzc_client_set_webrtc_media(client, &incomplete_media);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "rejected media replacement preserves registration") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  rc = gzc_client_set_peer_add_ice_server(client, test_peer_add_ice_server);
  if (expect(rc == GZC_OK, "client ICE hook") != 0) {
    gzc_client_destroy(client);
    return 1;
  }
  fail_next_malloc = true;
  rc = gzc_client_connect(client);
  if (expect(rc == GZC_ERR_NO_MEMORY && !fail_next_malloc,
             "connect reports fixed Opus ring allocation failure") != 0) {
    return 1;
  }
  fake_webrtc.opus_register_result = GZC_ERR_WEBRTC;
  rc = gzc_client_connect(client);
  fake_webrtc.opus_register_result = GZC_OK;
  if (expect(
          rc == GZC_ERR_WEBRTC &&
              fake_webrtc.opus_register_count == 1 &&
              fake_webrtc.opus_unregister_count == 1,
          "failed media registration unregisters partial callback") != 0) {
    return 1;
  }
  rc = gzc_client_connect(client);
  if (expect(rc == GZC_OK, "client connect") != 0) {
    return 1;
  }
  if (expect(gzc_client_set_admission_credential(client, NULL) == GZC_ERR_INVALID_ARGUMENT,
             "connected client rejects credential change") != 0)
    return 1;
  if (expect(fake_http.get_count == 1, "server-info get called once") != 0) {
    return 1;
  }
  if (expect(fake_http.post_count == 1, "http post called once") != 0) {
    return 1;
  }
  if (expect(
          fake_webrtc.create_channel_count == 2,
          "connect creates Packet and Event without an idle RPC channel") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.low_threshold == GZC_SERVICE_WRITE_LOW_WATER_DEFAULT,
             "default low-water threshold is installed") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.ice_server_count == 1, "server-info ICE server applied before offer") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.opus_register_count == 2,
             "Opus callback registered before offer") != 0) {
    return 1;
  }

  gzc_service_channel_t *same_service_first = NULL;
  gzc_service_channel_t *same_service_second = NULL;
  gzc_service_channel_t *different_service = NULL;
  rc = gzc_client_open_service_channel(
      client, 49, 1000, &same_service_first);
  if (rc == GZC_OK) {
    rc = gzc_client_open_service_channel(
        client, 49, 1000, &same_service_second);
  }
  if (rc == GZC_OK) {
    rc = gzc_client_open_service_channel(
        client, 48, 1000, &different_service);
  }
  if (expect(
          rc == GZC_OK && same_service_first != NULL &&
              same_service_second != NULL && different_service != NULL,
          "same-ID and different-ID service channels coexist") != 0) {
    return 1;
  }
  gzc_service_channel_close(same_service_first);
  gzc_rpc_frame_t coexist_eos = {.type = GZC_RPC_FRAME_EOS};
  if (expect(
          gzc_service_channel_send_frame(
              same_service_second, &coexist_eos) == GZC_OK &&
              gzc_service_channel_send_frame(
                  different_service, &coexist_eos) == GZC_OK,
          "closing one service channel leaves its peers usable") != 0) {
    return 1;
  }
  gzc_service_channel_close(same_service_second);
  gzc_service_channel_close(different_service);

  const gzc_rtc_channel_state_t service_terminal_states[] = {
      GZC_RTC_CHANNEL_CLOSED,
      GZC_RTC_CHANNEL_ERROR,
  };
  for (size_t i = 0;
       i < sizeof(service_terminal_states) /
               sizeof(service_terminal_states[0]);
       i++) {
    gzc_service_channel_t *terminal_channel = NULL;
    rc = gzc_client_open_service_channel(
        client, 49, 1000, &terminal_channel);
    int close_count_before_terminal = fake_webrtc.close_count;
    gzc_rtc_channel_info_t info;
    memset(&info, 0, sizeof(info));
    info.label = gzc_str_from_cstr("giznet/v1/service/49");
    info.stream_id = 49;
    info.ordered = true;
    info.reliable = true;
    if (rc == GZC_OK) {
      fake_emit_channel_state(
          &fake_webrtc,
          &fake_webrtc.edge_channel,
          &info,
          service_terminal_states[i]);
      fake_emit_channel_state(
          &fake_webrtc,
          &fake_webrtc.edge_channel,
          &info,
          service_terminal_states[i]);
    }
    if (expect(
            rc == GZC_OK && terminal_channel != NULL &&
                gzc_service_channel_send_frame(
                    terminal_channel, &coexist_eos) == GZC_ERR_CLOSED,
            "terminal service callback invalidates the borrowed channel") != 0) {
      return 1;
    }
    gzc_service_channel_close(terminal_channel);
    if (expect(
            fake_webrtc.close_count == close_count_before_terminal &&
                fake_webrtc.stale_close_count == 0,
            "terminal service cleanup skips provider close after duplicate notification") != 0) {
      return 1;
    }
  }

  gzc_service_channel_t *explicit_close_channel = NULL;
  rc = gzc_client_open_service_channel(
      client, 49, 1000, &explicit_close_channel);
  int close_count_before_explicit = fake_webrtc.close_count;
  gzc_service_channel_close(explicit_close_channel);
  gzc_rtc_channel_info_t explicit_close_info;
  memset(&explicit_close_info, 0, sizeof(explicit_close_info));
  explicit_close_info.label = gzc_str_from_cstr("giznet/v1/service/49");
  explicit_close_info.stream_id = 49;
  explicit_close_info.ordered = true;
  explicit_close_info.reliable = true;
  fake_emit_channel_state(
      &fake_webrtc,
      &fake_webrtc.edge_channel,
      &explicit_close_info,
      GZC_RTC_CHANNEL_CLOSED);
  if (expect(
          rc == GZC_OK &&
              fake_webrtc.close_count == close_count_before_explicit + 1 &&
              fake_webrtc.stale_close_count == 0,
          "explicit service close remains exactly once before a late terminal callback") != 0) {
    return 1;
  }

  gzc_service_channel_t *capacity_channels[15] = {0};
  for (size_t i = 0; i < 15u && rc == GZC_OK; i++) {
    rc = gzc_client_open_service_channel(
        client, 48, 1000, &capacity_channels[i]);
  }
  gzc_service_channel_t *overflow_channel = NULL;
  if (expect(rc == GZC_OK,
             "15 caller-created channels coexist with Event") != 0 ||
      expect(gzc_client_open_service_channel(
                 client, 48, 1000, &overflow_channel) ==
                     GZC_ERR_CHANNEL_LIMIT &&
                 overflow_channel == NULL,
             "sixteenth caller channel reports channel limit") != 0 ||
      expect(gzc_service_channel_send_frame(
                 capacity_channels[14], &coexist_eos) == GZC_OK,
             "channel-limit failure leaves existing channels usable") != 0) {
    return 1;
  }
  gzc_service_channel_close(capacity_channels[0]);
  capacity_channels[0] = NULL;
  rc = gzc_client_open_service_channel(
      client, 48, 1000, &capacity_channels[0]);
  if (expect(rc == GZC_OK && capacity_channels[0] != NULL,
             "released channel slot can be reused") != 0) {
    return 1;
  }
  for (size_t i = 0; i < 15u; i++) {
    gzc_service_channel_close(capacity_channels[i]);
  }

  gzc_service_channel_t *bounded_channel = NULL;
  rc = gzc_client_open_service_channel(client, 49, 1000, &bounded_channel);
  if (expect(rc == GZC_OK && bounded_channel != NULL,
             "open bounded service channel") != 0) {
    return 1;
  }
  int (*buffered_amount_fn)(gzc_rtc_channel_t *, uint64_t *) =
      webrtc.channel_buffered_amount;
  int (*set_low_threshold_fn)(gzc_rtc_channel_t *, uint64_t) =
      webrtc.channel_set_buffered_amount_low_threshold;
  webrtc.channel_buffered_amount = NULL;
  webrtc.channel_set_buffered_amount_low_threshold = NULL;
  fake_webrtc.would_block_send_call = fake_webrtc.send_calls + 1;
  gzc_buf_reset(&fake_webrtc.native_sent);
  int backpressure_poll_count = fake_webrtc.poll_count;
  rc = gzc_service_channel_send_frame(bounded_channel, &(gzc_rpc_frame_t){
                                                           .type = GZC_RPC_FRAME_EOS,
                                                       });
  fake_webrtc.would_block_send_call = 0;
  webrtc.channel_buffered_amount = buffered_amount_fn;
  webrtc.channel_set_buffered_amount_low_threshold = set_low_threshold_fn;
  if (expect(rc == GZC_OK && fake_webrtc.poll_count > backpressure_poll_count &&
                 fake_webrtc.native_sent.len == 4u,
             "would-block send retries without consuming the service bytes") != 0) {
    return 1;
  }
  uint8_t *large_payload =
      (uint8_t *)platform->malloc(platform->userdata, GZC_RPC_MAX_FRAME_SIZE);
  if (large_payload == NULL) {
    return 1;
  }
  memset(large_payload, 0xa5, GZC_RPC_MAX_FRAME_SIZE);
  gzc_rpc_frame_t large_frame;
  memset(&large_frame, 0, sizeof(large_frame));
  large_frame.type = GZC_RPC_FRAME_BINARY;
  large_frame.data = large_payload;
  large_frame.len = GZC_RPC_MAX_FRAME_SIZE;
  fake_webrtc.buffered_amount = GZC_SERVICE_WRITE_HIGH_WATER_DEFAULT;
  fake_webrtc.max_send_len = 0;
  gzc_buf_reset(&fake_webrtc.native_sent);
  int poll_count_before_write = fake_webrtc.poll_count;
  rc = gzc_service_channel_send_frame(bounded_channel, &large_frame);
  if (expect(rc == GZC_OK && fake_webrtc.poll_count > poll_count_before_write,
             "high water waits for low-water notification") != 0 ||
      expect(fake_webrtc.max_send_len == GZC_SERVICE_WRITE_CHUNK_SIZE,
             "service writes are chunked to 4 KiB") != 0 ||
      expect(fake_webrtc.native_sent.len == GZC_RPC_MAX_FRAME_SIZE + 4u &&
                 fake_webrtc.native_sent.data[0] == 0xffu &&
                 fake_webrtc.native_sent.data[1] == 0xffu &&
                 memcmp(fake_webrtc.native_sent.data + 4u,
                        large_payload,
                        GZC_RPC_MAX_FRAME_SIZE) == 0,
             "large borrowed frame preserves the service byte stream") != 0) {
    platform->free(platform->userdata, large_payload);
    return 1;
  }
  platform->free(platform->userdata, large_payload);

  gzc_buf_reset(&fake_webrtc.native_sent);
  fake_webrtc.buffered_amount = GZC_SERVICE_WRITE_HIGH_WATER_DEFAULT;
  fake_webrtc.emit_low_event = false;
  rc = gzc_service_channel_send_frame(bounded_channel, &(gzc_rpc_frame_t){
                                                           .type = GZC_RPC_FRAME_EOS,
                                                       });
  fake_webrtc.emit_low_event = true;
  if (expect(rc == GZC_OK && fake_webrtc.native_sent.len == 4u,
             "writer rechecks after a drain that races the low-water event") != 0) {
    return 1;
  }

  uint8_t partial_payload[GZC_SERVICE_WRITE_CHUNK_SIZE + 1u];
  memset(partial_payload, 0x5a, sizeof(partial_payload));
  gzc_rpc_frame_t partial_frame;
  memset(&partial_frame, 0, sizeof(partial_frame));
  partial_frame.type = GZC_RPC_FRAME_BINARY;
  partial_frame.data = partial_payload;
  partial_frame.len = sizeof(partial_payload);
  fake_webrtc.buffered_amount = 0;
  fake_webrtc.fail_send_call = fake_webrtc.send_calls + 2;
  int close_count_before_failure = fake_webrtc.close_count;
  rc = gzc_service_channel_send_frame(bounded_channel, &partial_frame);
  fake_webrtc.fail_send_call = 0;
  if (expect(rc == GZC_ERR_WEBRTC &&
                 fake_webrtc.close_count == close_count_before_failure + 1 &&
                 fake_webrtc.last_closed == &fake_webrtc.edge_channel,
             "partial service write failure closes the channel") != 0 ||
      expect(gzc_service_channel_send_frame(bounded_channel, &partial_frame) == GZC_ERR_CLOSED,
             "partial service write failure is locally terminal") != 0) {
    return 1;
  }
  gzc_buf_reset(&fake_webrtc.outgoing);
  gzc_buf_reset(&fake_webrtc.native_sent);
  fake_webrtc.buffered_amount = 0;
  gzc_service_channel_close(bounded_channel);
  if (expect(fake_webrtc.close_count == close_count_before_failure + 1,
             "releasing a failed service channel does not close it twice") != 0) {
    return 1;
  }

  gzc_service_channel_t *timeout_channel = NULL;
  rc = gzc_client_open_service_channel(client, 49, 1000, &timeout_channel);
  if (expect(rc == GZC_OK && timeout_channel != NULL,
             "open service channel for write timeout") != 0) {
    return 1;
  }
  fake_webrtc.drain_on_poll = false;
  fake_webrtc.buffered_amount = GZC_SERVICE_WRITE_HIGH_WATER_DEFAULT;
  gzc_buf_reset(&fake_webrtc.native_sent);
  int64_t timeout_start = clock.instant_ms;
  int64_t unix_start = clock.unix_ms;
  close_count_before_failure = fake_webrtc.close_count;
  rc = gzc_service_channel_send_frame(timeout_channel, &partial_frame);
  if (expect(rc == GZC_ERR_TIMEOUT && fake_webrtc.native_sent.len == 0 &&
                 fake_webrtc.close_count == close_count_before_failure + 1,
             "write timeout before the first chunk closes the channel") != 0 ||
      expect(clock.instant_ms - timeout_start >= config.write_timeout_ms &&
                 clock.unix_ms < unix_start,
             "write timeout uses instant time while Unix time moves backward") != 0) {
    return 1;
  }
  gzc_service_channel_close(timeout_channel);

  timeout_channel = NULL;
  rc = gzc_client_open_service_channel(client, 49, 1000, &timeout_channel);
  if (expect(rc == GZC_OK && timeout_channel != NULL,
             "reopen service channel for partial write timeout") != 0) {
    return 1;
  }
  fake_webrtc.buffered_amount = GZC_SERVICE_WRITE_HIGH_WATER_DEFAULT - 1u;
  gzc_buf_reset(&fake_webrtc.native_sent);
  gzc_buf_reset(&fake_webrtc.outgoing);
  close_count_before_failure = fake_webrtc.close_count;
  rc = gzc_service_channel_send_frame(timeout_channel, &partial_frame);
  if (expect(rc == GZC_ERR_TIMEOUT && fake_webrtc.native_sent.len == 4u &&
                 fake_webrtc.close_count == close_count_before_failure + 1,
             "write timeout after a partial frame is terminal") != 0 ||
      expect(gzc_service_channel_send_frame(timeout_channel, &partial_frame) == GZC_ERR_CLOSED,
             "partial timeout never retries later chunks") != 0) {
    return 1;
  }
  gzc_buf_reset(&fake_webrtc.outgoing);
  gzc_service_channel_close(timeout_channel);
  fake_webrtc.drain_on_poll = true;
  fake_webrtc.buffered_amount = 0;

  timeout_channel = NULL;
  rc = gzc_client_open_service_channel(client, 49, 1000, &timeout_channel);
  if (expect(rc == GZC_OK && timeout_channel != NULL,
             "open service channel for read timeout") != 0) {
    return 1;
  }
  gzc_buf_t timeout_read;
  gzc_buf_init(&timeout_read);
  timeout_start = clock.instant_ms;
  unix_start = clock.unix_ms;
  rc = gzc_service_channel_read_frame(timeout_channel, 25, &timeout_read);
  if (expect(rc == GZC_ERR_TIMEOUT && clock.instant_ms - timeout_start >= 25 &&
                 clock.unix_ms < unix_start,
             "read timeout uses instant time while Unix time moves backward") != 0) {
    return 1;
  }
  gzc_buf_free(&timeout_read, platform);
  gzc_service_channel_close(timeout_channel);

  gzc_event_stream_t *event_stream = NULL;
  const int event_channel_create_count = fake_webrtc.create_channel_count;
  const int event_channel_close_count = fake_webrtc.close_count;
  rc = gzc_event_stream_open(client, 1000, &event_stream);
  if (expect(rc == GZC_OK && event_stream != NULL,
             "open Peer Event Stream") != 0) {
    return 1;
  }
  gzc_event_stream_t *duplicate_event_stream = NULL;
  rc = gzc_event_stream_open(client, 1000, &duplicate_event_stream);
  if (expect(
          rc == GZC_ERR_INVALID_ARGUMENT &&
              duplicate_event_stream == NULL &&
              fake_webrtc.create_channel_count ==
                  event_channel_create_count,
          "second Event access handle is rejected without a new channel") !=
      0) {
    return 1;
  }
  gzc_peer_event_t outbound_event =
      gizclaw_events_v1_PeerEvent_init_zero;
  outbound_event.version = GZC_PEER_EVENT_VERSION;
  outbound_event.type =
      gizclaw_events_v1_PeerEventType_PEER_EVENT_TYPE_BOS;
  outbound_event.which_payload = gizclaw_events_v1_PeerEvent_bos_tag;
  outbound_event.payload.bos.kind =
      gizclaw_events_v1_StreamKind_STREAM_KIND_AUDIO;
  (void)snprintf(
      outbound_event.payload.bos.stream_id,
      sizeof(outbound_event.payload.bos.stream_id),
      "%s",
      "audio-c");
  gzc_buf_reset(&fake_webrtc.sent);
  rc = gzc_event_stream_send(event_stream, &outbound_event);
  if (expect(rc == GZC_OK, "encode and send Nanopb Peer Event") != 0) {
    return 1;
  }
  gzc_peer_event_t invalid_domain_event =
      gizclaw_events_v1_PeerEvent_init_zero;
  invalid_domain_event.version = GZC_PEER_EVENT_VERSION;
  invalid_domain_event.type =
      gizclaw_events_v1_PeerEventType_PEER_EVENT_TYPE_WORKSPACE_HISTORY_UPDATED;
  invalid_domain_event.which_payload =
      gizclaw_events_v1_PeerEvent_workspace_history_updated_tag;
  (void)snprintf(
      invalid_domain_event.payload.workspace_history_updated.workspace_name,
      sizeof(invalid_domain_event.payload.workspace_history_updated.workspace_name),
      "%s",
      " ");
  if (expect(
          gzc_event_stream_send(event_stream, &invalid_domain_event) ==
              GZC_ERR_RPC,
          "reject Peer Event with missing resource identifier") != 0) {
    return 1;
  }
  gzc_rpc_frame_t event_frame;
  rc = gzc_rpc_frame_decode(
      fake_webrtc.sent.data, fake_webrtc.sent.len, &event_frame);
  if (expect(
          rc == GZC_OK && event_frame.type == GZC_RPC_FRAME_BINARY,
          "Peer Event uses binary frame") != 0) {
    return 1;
  }
  gzc_peer_event_t sent_event =
      gizclaw_events_v1_PeerEvent_init_zero;
  pb_istream_t sent_event_input =
      pb_istream_from_buffer(event_frame.data, event_frame.len);
  if (expect(
          pb_decode(
              &sent_event_input,
              gizclaw_events_v1_PeerEvent_fields,
              &sent_event) &&
              sent_event.type ==
                  gizclaw_events_v1_PeerEventType_PEER_EVENT_TYPE_BOS &&
              sent_event.which_payload ==
                  gizclaw_events_v1_PeerEvent_bos_tag,
          "sent Peer Event decodes with Nanopb") != 0) {
    return 1;
  }

  (void)snprintf(
      outbound_event.payload.bos.stream_id,
      sizeof(outbound_event.payload.bos.stream_id),
      "%s",
      "\t\n\v\f\r ");
  if (expect(
          gzc_event_stream_send(event_stream, &outbound_event) == GZC_ERR_RPC,
          "reject Event identifier containing only ASCII whitespace") != 0) {
    return 1;
  }
  outbound_event.payload.bos.stream_id[0] = (char)0x80;
  outbound_event.payload.bos.stream_id[1] = '\0';
  if (expect(
          gzc_event_stream_send(event_stream, &outbound_event) == GZC_OK,
          "treat a high Event identifier byte as non-whitespace") != 0) {
    return 1;
  }
  (void)snprintf(
      outbound_event.payload.bos.stream_id,
      sizeof(outbound_event.payload.bos.stream_id),
      "%s",
      "audio-c");
  gzc_event_stream_close(event_stream);
  if (expect(
          fake_webrtc.close_count == event_channel_close_count &&
              fake_webrtc.create_channel_count ==
                  event_channel_create_count,
          "Event handle close leaves the physical channel open") != 0) {
    return 1;
  }

  event_stream = NULL;
  rc = gzc_event_stream_open(client, 1000, &event_stream);
  if (expect(
          rc == GZC_OK && event_stream != NULL &&
              fake_webrtc.create_channel_count ==
                  event_channel_create_count,
          "reopen Peer Event access reuses the physical channel") != 0) {
    return 1;
  }
  outbound_event = (gzc_peer_event_t)gizclaw_events_v1_PeerEvent_init_zero;
  outbound_event.version = GZC_PEER_EVENT_VERSION;
  outbound_event.type = gizclaw_events_v1_PeerEventType_PEER_EVENT_TYPE_AUDIO_INPUT_READY;
  outbound_event.which_payload = gizclaw_events_v1_PeerEvent_audio_input_ready_tag;
  (void)snprintf(outbound_event.payload.audio_input_ready.stream_id,
                 sizeof(outbound_event.payload.audio_input_ready.stream_id), "%s", "audio-c");
  gzc_buf_t event_payload;
  gzc_buf_t encoded_event_frame;
  gzc_buf_init(&event_payload);
  gzc_buf_init(&encoded_event_frame);
  rc = encode_test_pb_message(
      platform,
      gizclaw_events_v1_PeerEvent_fields,
      &outbound_event,
      &event_payload);
  if (rc == GZC_OK) {
    rc = append_test_frame(
        platform,
        &encoded_event_frame,
        GZC_RPC_FRAME_BINARY,
        event_payload.data,
        event_payload.len);
  }
  if (expect(rc == GZC_OK, "frame inbound Peer Event") != 0) {
    return 1;
  }
  gzc_rtc_channel_info_t event_info;
  memset(&event_info, 0, sizeof(event_info));
  event_info.label = gzc_str_from_cstr("giznet/v1/service/32");
  event_info.stream_id = 32;
  event_info.ordered = true;
  event_info.reliable = true;
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata,
      &fake_webrtc.peer,
      &fake_webrtc.service_channels[15],
      &event_info,
      encoded_event_frame.data,
      encoded_event_frame.len,
      false);
  gzc_peer_event_t inbound_event =
      gizclaw_events_v1_PeerEvent_init_zero;
  rc = gzc_event_stream_read(event_stream, 1000, &inbound_event);
  if (expect(
          rc == GZC_OK &&
              inbound_event.which_payload ==
                  gizclaw_events_v1_PeerEvent_audio_input_ready_tag &&
              strcmp(inbound_event.payload.audio_input_ready.stream_id, "audio-c") == 0,
          "read input-ready acknowledgement with Nanopb") != 0) {
    return 1;
  }
  gzc_buf_reset(&encoded_event_frame);
  rc = append_test_frame(
      platform,
      &encoded_event_frame,
      GZC_RPC_FRAME_JSON,
      NULL,
      0);
  if (rc == GZC_OK) {
    fake_webrtc.callbacks.on_channel_message(
        fake_webrtc.callbacks.userdata,
        &fake_webrtc.peer,
        &fake_webrtc.service_channels[15],
        &event_info,
        encoded_event_frame.data,
        encoded_event_frame.len,
        false);
    inbound_event.version = 99;
    rc = gzc_event_stream_read(event_stream, 1000, &inbound_event);
  }
  if (expect(
          rc == GZC_ERR_RPC && inbound_event.version == 0,
          "reject JSON Peer Event and reset output") != 0) {
    return 1;
  }
  gzc_buf_free(&event_payload, platform);
  gzc_buf_free(&encoded_event_frame, platform);
  gzc_event_stream_close(event_stream);

  gzc_json_t malformed_json = {gzc_str_from_cstr("{\"public_key\":\"x\",}")};
  if (expect(gzc_json_validate_object(malformed_json.raw) == GZC_ERR_JSON, "malformed object rejected") != 0) {
    return 1;
  }
  malformed_json.raw = gzc_str_from_cstr("{\"value\":-}");
  if (expect(gzc_json_validate_object(malformed_json.raw) == GZC_ERR_JSON, "malformed number rejected") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_PingRequest ping;
  memset(&ping, 0, sizeof(ping));
  ping.client_send_time = 42;
  gzc_buf_t params;
  gzc_buf_init(&params);
  rc = encode_test_pb_message(platform, gizclaw_rpc_v1_PingRequest_fields, &ping, &params);
  if (expect(rc == GZC_OK, "encode ping request") != 0) {
    return 1;
  }
  gzc_rpc_response_t response;
  rc = test_rpc_call(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      &response);
  if (expect(rc == GZC_OK, "rpc call") != 0) {
    return 1;
  }
  if (expect(response.result_payload.len > 0, "rpc call captured result payload") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.sent.len > 0, "channel send captured payload") != 0) {
    return 1;
  }
  gzc_rpc_frame_t sent_frame;
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &sent_frame);
  if (expect(rc == GZC_OK && sent_frame.type == GZC_RPC_FRAME_BINARY, "request protobuf frame") != 0) {
    return 1;
  }
  unsigned method_id = 0;
  rc = read_test_proto_method_id(gzc_str_from_parts((const char *)sent_frame.data, sent_frame.len), &method_id);
  if (expect(rc == GZC_OK, "request method id field") != 0) {
    return 1;
  }
  if (expect(method_id == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING, "request method id value") != 0) {
    return 1;
  }
  if (test_firmware_metadata_getter(client, &fake_webrtc) != 0) {
    return 1;
  }
  if (test_workspace_list_rpc(client, &fake_webrtc) != 0) {
    return 1;
  }
  if (expect(gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_API_KEY_CREATE == 96, "API key create method id value") != 0) {
    return 1;
  }
  if (expect(gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_API_KEY_LIST == 97, "API key list method id value") != 0) {
    return 1;
  }
  if (expect(gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_API_KEY_REVOKE == 98, "API key revoke method id value") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_APIKeyCreateResponse api_key_response =
      gizclaw_rpc_v1_APIKeyCreateResponse_init_zero;
  api_key_response.has_value = true;
  strcpy(api_key_response.value.name, "key_0123456789012345678901");
  strcpy(api_key_response.value.display_name, "phone");
  strcpy(api_key_response.value.prefix, "gizclaw_sk_v1_01234567...");
  strcpy(api_key_response.value.api_key, "gizclaw_sk_v1_0123456789012345678901234567890123456789012");
  api_key_response.value.manage_api_keys = true;
  strcpy(api_key_response.value.created_at, "2026-08-19T00:00:00Z");
  strcpy(api_key_response.api_key, "gizclaw_sk_v1_0123456789012345678901234567890123456789012");
  uint8_t api_key_payload[gizclaw_rpc_v1_APIKeyCreateResponse_size];
  pb_ostream_t api_key_output =
      pb_ostream_from_buffer(api_key_payload, sizeof(api_key_payload));
  if (expect(
          pb_encode(
              &api_key_output,
              gizclaw_rpc_v1_APIKeyCreateResponse_fields,
              &api_key_response),
          "API key response encode") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_APIKeyCreateResponse decoded_api_key_response =
      gizclaw_rpc_v1_APIKeyCreateResponse_init_zero;
  pb_istream_t api_key_input =
      pb_istream_from_buffer(api_key_payload, api_key_output.bytes_written);
  if (expect(
          pb_decode(
              &api_key_input,
              gizclaw_rpc_v1_APIKeyCreateResponse_fields,
              &decoded_api_key_response) &&
              decoded_api_key_response.has_value &&
              decoded_api_key_response.value.manage_api_keys &&
              strcmp(decoded_api_key_response.value.name, api_key_response.value.name) == 0 &&
              strcmp(decoded_api_key_response.value.api_key, api_key_response.value.api_key) == 0 &&
              strcmp(decoded_api_key_response.api_key, api_key_response.api_key) == 0,
          "API key response round trip") != 0) {
    return 1;
  }

  gzc_buf_reset(&fake_webrtc.sent);
  gizclaw_rpc_v1_WorkspaceParametersSetRequest workspace_input =
      gizclaw_rpc_v1_WorkspaceParametersSetRequest_init_zero;
  strcpy(workspace_input.name, "journey-1");
  workspace_input.has_parameters = true;
  workspace_input.parameters.has_input = true;
  workspace_input.parameters.input = gizclaw_rpc_v1_WorkspaceInputMode_WORKSPACE_INPUT_MODE_REALTIME;
  gzc_buf_t workspace_input_params;
  gzc_buf_init(&workspace_input_params);
  rc = encode_test_pb_message(
      platform,
      gizclaw_rpc_v1_WorkspaceParametersSetRequest_fields,
      &workspace_input,
      &workspace_input_params);
  if (expect(rc == GZC_OK, "encode workspace parameters set request") != 0) {
    return 1;
  }
  memset(&response, 0, sizeof(response));
  rc = test_rpc_call(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_WORKSPACE_PARAMETERS_SET,
      gzc_str_from_parts((const char *)workspace_input_params.data, workspace_input_params.len),
      &response);
  if (expect(rc == GZC_OK, "workspace parameters set rpc call") != 0) {
    return 1;
  }
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &sent_frame);
  if (expect(rc == GZC_OK && sent_frame.type == GZC_RPC_FRAME_BINARY, "workspace parameters set request frame") != 0) {
    return 1;
  }
  method_id = 0;
  rc = read_test_proto_method_id(gzc_str_from_parts((const char *)sent_frame.data, sent_frame.len), &method_id);
  if (expect(rc == GZC_OK, "workspace parameters set method id field") != 0) {
    return 1;
  }
  if (expect(
          method_id == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_WORKSPACE_PARAMETERS_SET &&
              method_id == 110,
          "workspace parameters set method id value") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_WorkspaceParametersSetRequest decoded_workspace_input =
      gizclaw_rpc_v1_WorkspaceParametersSetRequest_init_zero;
  rc = decode_test_pb_message(
      gzc_str_from_parts((const char *)workspace_input_params.data, workspace_input_params.len),
      gizclaw_rpc_v1_WorkspaceParametersSetRequest_fields,
      &decoded_workspace_input);
  if (expect(
          rc == GZC_OK && strcmp(decoded_workspace_input.name, "journey-1") == 0 &&
              decoded_workspace_input.has_parameters && decoded_workspace_input.parameters.has_input &&
              decoded_workspace_input.parameters.input ==
                  gizclaw_rpc_v1_WorkspaceInputMode_WORKSPACE_INPUT_MODE_REALTIME,
          "workspace parameters set request round trip") != 0) {
    return 1;
  }
  gzc_buf_free(&workspace_input_params, platform);

  gizclaw_rpc_v1_ServerReloadRunWorkspaceWithOptionsRequest reload_options =
      gizclaw_rpc_v1_ServerReloadRunWorkspaceWithOptionsRequest_init_zero;
  reload_options.has_workspace_name = true;
  strcpy(reload_options.workspace_name, "journey-1");
  reload_options.has_parameters = true;
  reload_options.parameters.has_input = true;
  reload_options.parameters.input = gizclaw_rpc_v1_WorkspaceInputMode_WORKSPACE_INPUT_MODE_REALTIME;
  gzc_buf_t reload_params;
  gzc_buf_init(&reload_params);
  rc = encode_test_pb_message(platform, gizclaw_rpc_v1_ServerReloadRunWorkspaceWithOptionsRequest_fields,
                              &reload_options, &reload_params);
  if (expect(rc == GZC_OK, "encode reload options") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_ServerReloadRunWorkspaceWithOptionsRequest decoded_reload =
      gizclaw_rpc_v1_ServerReloadRunWorkspaceWithOptionsRequest_init_zero;
  rc = decode_test_pb_message(gzc_str_from_parts((const char *)reload_params.data, reload_params.len),
                              gizclaw_rpc_v1_ServerReloadRunWorkspaceWithOptionsRequest_fields, &decoded_reload);
  if (expect(rc == GZC_OK && decoded_reload.has_workspace_name &&
                 strcmp(decoded_reload.workspace_name, "journey-1") == 0 &&
                 decoded_reload.has_parameters && decoded_reload.parameters.has_input &&
                 decoded_reload.parameters.input == gizclaw_rpc_v1_WorkspaceInputMode_WORKSPACE_INPUT_MODE_REALTIME,
             "reload options round trip") != 0) {
    return 1;
  }
  gzc_buf_free(&reload_params, platform);

  /* app_config decodes into static buffers: a full 4096-byte value and a full
     page of keys must round trip without heap allocation. */
  gizclaw_rpc_v1_AppConfigGetResponse app_config_value =
      gizclaw_rpc_v1_AppConfigGetResponse_init_zero;
  memset(app_config_value.value, 'x', 4096);
  app_config_value.value[4096] = '\0';
  strcpy(app_config_value.runtime_profile_revision, "revision");
  gzc_buf_t app_config_params;
  gzc_buf_init(&app_config_params);
  rc = encode_test_pb_message(platform, gizclaw_rpc_v1_AppConfigGetResponse_fields,
                              &app_config_value, &app_config_params);
  if (expect(rc == GZC_OK, "encode app config get response") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_AppConfigGetResponse decoded_app_config =
      gizclaw_rpc_v1_AppConfigGetResponse_init_zero;
  rc = decode_test_pb_message(
      gzc_str_from_parts((const char *)app_config_params.data, app_config_params.len),
      gizclaw_rpc_v1_AppConfigGetResponse_fields, &decoded_app_config);
  if (expect(rc == GZC_OK && strlen(decoded_app_config.value) == 4096 &&
                 strcmp(decoded_app_config.runtime_profile_revision, "revision") == 0,
             "app config value round trip") != 0) {
    return 1;
  }
  gzc_buf_free(&app_config_params, platform);

  gizclaw_rpc_v1_AppConfigListResponse app_config_keys =
      gizclaw_rpc_v1_AppConfigListResponse_init_zero;
  app_config_keys.keys_count = 64;
  for (size_t key_index = 0; key_index < 64; key_index++) {
    snprintf(app_config_keys.keys[key_index], sizeof(app_config_keys.keys[key_index]),
             "app.key-%02zu", key_index);
  }
  gzc_buf_t app_config_keys_params;
  gzc_buf_init(&app_config_keys_params);
  rc = encode_test_pb_message(platform, gizclaw_rpc_v1_AppConfigListResponse_fields,
                              &app_config_keys, &app_config_keys_params);
  if (expect(rc == GZC_OK, "encode app config list response") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_AppConfigListResponse decoded_app_config_keys =
      gizclaw_rpc_v1_AppConfigListResponse_init_zero;
  rc = decode_test_pb_message(
      gzc_str_from_parts((const char *)app_config_keys_params.data, app_config_keys_params.len),
      gizclaw_rpc_v1_AppConfigListResponse_fields, &decoded_app_config_keys);
  if (expect(rc == GZC_OK && decoded_app_config_keys.keys_count == 64 &&
                 strcmp(decoded_app_config_keys.keys[63], "app.key-63") == 0,
             "app config key page round trip") != 0) {
    return 1;
  }
  gzc_buf_free(&app_config_keys_params, platform);

  gzc_buf_reset(&fake_webrtc.sent);
  int create_channel_count_before_edge = fake_webrtc.create_channel_count;
  memset(&response, 0, sizeof(response));
  rc = test_rpc_call(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_PEER_LOOKUP,
      gzc_str_from_parts((const char *)params.data, params.len),
      &response);
  if (expect(rc == GZC_OK, "edge rpc call") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.create_channel_count == create_channel_count_before_edge + 1, "edge rpc opens service 49 channel") != 0) {
    return 1;
  }
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &sent_frame);
  if (expect(rc == GZC_OK && sent_frame.type == GZC_RPC_FRAME_BINARY, "edge request protobuf frame") != 0) {
    return 1;
  }
  method_id = 0;
  rc = read_test_proto_method_id(gzc_str_from_parts((const char *)sent_frame.data, sent_frame.len), &method_id);
  if (expect(rc == GZC_OK, "edge request method id field") != 0) {
    return 1;
  }
  if (expect(method_id == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_PEER_LOOKUP, "edge request method id value") != 0) {
    return 1;
  }

  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO_CONTINUATION;
  memset(&response, 0, sizeof(response));
  rc = test_rpc_call(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      &response);
  if (expect(rc == GZC_OK, "rpc call continuation response") != 0) {
    return 1;
  }
  if (expect(response.result_payload.len > 0, "rpc call continuation captured result payload") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_PingResponse decoded;
  memset(&decoded, 0, sizeof(decoded));
  rc = decode_test_pb_message(response.result_payload, gizclaw_rpc_v1_PingResponse_fields, &decoded);
  if (expect(rc == GZC_OK && decoded.server_time == 99, "decode ping response") != 0) {
    return 1;
  }

  gizclaw_rpc_v1_SpeechTranscribeRequest transcribe_request =
      gizclaw_rpc_v1_SpeechTranscribeRequest_init_zero;
  strcpy(transcribe_request.model_name, "asr-main");
  strcpy(transcribe_request.content_type,
         "audio/L16;rate=16000;channels=1");
  gzc_buf_t speech_params;
  gzc_buf_init(&speech_params);
  rc = encode_test_pb_message(
      platform, gizclaw_rpc_v1_SpeechTranscribeRequest_fields,
      &transcribe_request, &speech_params);
  fake_webrtc.response_mode = FAKE_RESPONSE_SPEECH_TRANSCRIBE;
  stream_count_t speech_stream_count;
  memset(&speech_stream_count, 0, sizeof(speech_stream_count));
  gzc_rpc_request_t *speech_request = NULL;
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_start_stream(
        client, 0u,
        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_SERVER_SPEECH_TRANSCRIBE,
        gzc_str_from_parts((const char *)speech_params.data,
                           speech_params.len),
        5000, count_stream_frame, &speech_stream_count, NULL,
        &speech_request);
  }
  const uint8_t speech_input[] = {0x01, 0x02, 0x03, 0x04};
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_write(speech_request, speech_input,
                                     sizeof(speech_input))) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 0);
  }
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_finish_write(speech_request)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 0);
  }
  gzc_rpc_response_t speech_response;
  while (rc == GZC_OK &&
         (rc = gzc_rpc_request_result(speech_request, &speech_response)) ==
             GZC_ERR_WOULD_BLOCK) {
    rc = gzc_client_poll(client, 0);
  }
  gizclaw_rpc_v1_SpeechTranscribeResponse transcription =
      gizclaw_rpc_v1_SpeechTranscribeResponse_init_zero;
  if (rc == GZC_OK) {
    rc = decode_test_pb_message(
        speech_response.result_payload,
        gizclaw_rpc_v1_SpeechTranscribeResponse_fields, &transcription);
  }
  if (expect(
          rc == GZC_OK && strcmp(transcription.transcript, "hello") == 0 &&
              speech_stream_count.envelope_count == 1 &&
              speech_stream_count.eos_count == 1,
          "mixed request writes data and receives response through poll") !=
      0) {
    gzc_rpc_request_destroy(speech_request);
    gzc_buf_free(&speech_params, platform);
    return 1;
  }
  if (expect(
          gzc_rpc_request_write(speech_request, speech_input,
                                sizeof(speech_input)) == GZC_ERR_CLOSED &&
              gzc_rpc_request_finish_write(speech_request) == GZC_OK,
          "mixed request rejects data after request EOS") != 0) {
    gzc_rpc_request_destroy(speech_request);
    gzc_buf_free(&speech_params, platform);
    return 1;
  }
  gzc_rpc_request_destroy(speech_request);
  gzc_buf_free(&speech_params, platform);

  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO_OVERSIZED_CONTINUATION;
  memset(&response, 0, sizeof(response));
  rc = test_rpc_call(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      &response);
  if (expect(rc == GZC_ERR_RPC, "rpc call rejects oversized continuation response") != 0) {
    return 1;
  }
  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO;

  fake_webrtc.defer_next_service_open = true;
  const int poll_count_before_async_start = fake_webrtc.poll_count;
  const int close_count_before_async_start = fake_webrtc.close_count;
  gzc_rpc_request_t *unopened_request = NULL;
  rc = gzc_rpc_request_start(
      client, 48u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL, &unopened_request);
  if (expect(
          rc == GZC_OK && unopened_request != NULL &&
              fake_webrtc.poll_count == poll_count_before_async_start,
          "request start does not poll while its DataChannel opens") != 0 ||
      expect(
          gzc_rpc_request_result(unopened_request, &response) ==
              GZC_ERR_WOULD_BLOCK,
          "unopened request remains pending") != 0) {
    gzc_rpc_request_destroy(unopened_request);
    return 1;
  }
  gzc_rpc_request_destroy(unopened_request);
  if (expect(
          fake_webrtc.close_count == close_count_before_async_start + 1,
          "destroy closes an unopened request channel") != 0) {
    return 1;
  }

  fake_webrtc.response_mode = FAKE_RESPONSE_DEFERRED_PROTO;
  gzc_rpc_request_t *async_requests[2] = {NULL, NULL};
  gzc_rtc_channel_t *async_channels[2] = {NULL, NULL};
  for (size_t i = 0; i < 2u; i++) {
    rc = gzc_rpc_request_start(
        client,
        0u,
        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
        gzc_str_from_parts((const char *)params.data, params.len),
        1000, NULL,
        &async_requests[i]);
    async_channels[i] = fake_webrtc.last_send_channel;
    if (expect(
            rc == GZC_OK && async_requests[i] != NULL &&
                async_channels[i] != NULL,
            "public unary request owns its service channel") != 0) {
      return 1;
    }
  }
  gzc_rpc_response_t async_response_first;
  gzc_rpc_response_t async_response_second;
  if (expect(
          gzc_rpc_request_result(
              async_requests[0], &async_response_first) ==
                  GZC_ERR_WOULD_BLOCK &&
              gzc_rpc_request_result(
                  async_requests[1], &async_response_second) ==
                  GZC_ERR_WOULD_BLOCK,
          "concurrent unary requests remain pending without caller polling") !=
      0) {
    return 1;
  }
  rc = send_deferred_rpc_response(
      &fake_webrtc, async_channels[1], 202, false);
  if (rc == GZC_OK) {
    rc = gzc_client_poll(client, 0);
  }
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_result(
        async_requests[1], &async_response_second);
  }
  gzc_str_t second_result_view = async_response_second.result_payload;
  rc = rc == GZC_OK
           ? send_deferred_rpc_response(
                 &fake_webrtc, async_channels[0], 101, false)
           : rc;
  if (rc == GZC_OK) {
    rc = gzc_client_poll(client, 0);
  }
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_result(
        async_requests[0], &async_response_first);
  }
  gizclaw_rpc_v1_PingResponse async_first_ping =
      gizclaw_rpc_v1_PingResponse_init_zero;
  gizclaw_rpc_v1_PingResponse async_second_ping =
      gizclaw_rpc_v1_PingResponse_init_zero;
  if (rc == GZC_OK) {
    rc = decode_test_pb_message(
        async_response_first.result_payload,
        gizclaw_rpc_v1_PingResponse_fields,
        &async_first_ping);
  }
  if (rc == GZC_OK) {
    rc = decode_test_pb_message(
        second_result_view,
        gizclaw_rpc_v1_PingResponse_fields,
        &async_second_ping);
  }
  if (expect(
          rc == GZC_OK && async_first_ping.server_time == 101 &&
              async_second_ping.server_time == 202,
          "request-owned response views survive sibling completion") != 0) {
    return 1;
  }
  gzc_rpc_request_destroy(async_requests[0]);
  gzc_rpc_request_destroy(async_requests[1]);

  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO_ERROR;
  gzc_rpc_request_t *remote_error_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &remote_error_request);
  memset(&async_response_first, 0, sizeof(async_response_first));
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_result(
        remote_error_request, &async_response_first);
  }
  if (expect(
          rc == GZC_OK && async_response_first.has_error &&
              async_response_first.error.code == 7,
          "remote unary RPC errors remain successful transport results") != 0) {
    return 1;
  }
  gzc_rpc_request_destroy(remote_error_request);
  fake_webrtc.response_mode = FAKE_RESPONSE_DEFERRED_PROTO;

  gzc_rpc_request_t *failed_request = NULL;
  gzc_rpc_request_t *healthy_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &failed_request);
  gzc_rtc_channel_t *failed_channel = fake_webrtc.last_send_channel;
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_start(
        client,
        0u,
        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
        gzc_str_from_parts((const char *)params.data, params.len),
        1000, NULL,
        &healthy_request);
  }
  gzc_rtc_channel_t *healthy_channel = fake_webrtc.last_send_channel;
  if (rc == GZC_OK) {
    rc = send_deferred_rpc_response(
        &fake_webrtc, failed_channel, 303, true);
  }
  if (rc == GZC_OK) {
    rc = gzc_client_poll(client, 0);
  }
  if (expect(
          rc == GZC_OK &&
              gzc_rpc_request_result(
                  failed_request, &async_response_first) ==
                  GZC_ERR_NO_MEMORY,
          "request-local allocation failure remains local") != 0) {
    return 1;
  }
  rc = send_deferred_rpc_response(
      &fake_webrtc, healthy_channel, 404, false);
  if (rc == GZC_OK) {
    rc = gzc_client_poll(client, 0);
  }
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_result(
        healthy_request, &async_response_second);
  }
  if (expect(rc == GZC_OK, "sibling unary request survives local OOM") != 0) {
    return 1;
  }
  gzc_rpc_request_destroy(failed_request);
  gzc_rpc_request_destroy(healthy_request);

  gzc_rpc_request_t *cancelled_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &cancelled_request);
  gzc_rpc_request_cancel(cancelled_request);
  gzc_rpc_request_cancel(cancelled_request);
  if (expect(
          rc == GZC_OK &&
              gzc_rpc_request_result(
                  cancelled_request, &async_response_first) ==
                  GZC_ERR_CLOSED,
          "unary request cancellation is idempotent") != 0) {
    return 1;
  }
  gzc_rpc_request_destroy(cancelled_request);
  gzc_rpc_request_destroy(NULL);

  gzc_rpc_request_t *remote_closed_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &remote_closed_request);
  gzc_rtc_channel_t *remote_closed_channel = fake_webrtc.last_send_channel;
  if (rc == GZC_OK) {
    fake_emit_channel_state(
        &fake_webrtc,
        remote_closed_channel,
        NULL,
        GZC_RTC_CHANNEL_CLOSED);
    rc = gzc_client_poll(client, 0);
  }
  if (expect(
          rc == GZC_OK &&
              gzc_rpc_request_result(
                  remote_closed_request, &async_response_first) ==
                  GZC_ERR_CLOSED,
          "remote close before response EOS terminates only its request") != 0) {
    return 1;
  }
  gzc_rpc_request_destroy(remote_closed_request);

  gzc_rpc_request_t *transport_failed_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &transport_failed_request);
  fake_webrtc.poll_result_once = GZC_ERR_WEBRTC;
  if (rc == GZC_OK) {
    rc = gzc_client_poll(client, 0);
  }
  if (expect(
          rc == GZC_ERR_WEBRTC &&
              gzc_rpc_request_result(
                  transport_failed_request, &async_response_first) ==
                  GZC_ERR_WEBRTC,
          "client poll transport error terminates pending unary requests") !=
      0) {
    return 1;
  }
  gzc_rpc_request_destroy(transport_failed_request);
  rc = GZC_OK;

  gzc_rpc_request_t *timeout_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      5, NULL,
      &timeout_request);
  clock.instant_ms += 10;
  if (expect(
          rc == GZC_OK &&
              gzc_rpc_request_result(
                  timeout_request, &async_response_first) ==
                  GZC_ERR_TIMEOUT,
          "unary request result enforces its total deadline without polling") !=
      0) {
    return 1;
  }
  gzc_rpc_request_destroy(timeout_request);

  gzc_rpc_request_t *poll_timeout_request = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      5, NULL,
      &poll_timeout_request);
  if (rc == GZC_OK) {
    rc = gzc_client_poll(client, -1);
  }
  if (expect(
          rc == GZC_OK && fake_webrtc.last_poll_timeout_ms == 5 &&
              gzc_rpc_request_result(
                  poll_timeout_request, &async_response_first) ==
                  GZC_ERR_TIMEOUT,
          "client poll clamps idle waits to the nearest request deadline") !=
      0) {
    return 1;
  }
  gzc_rpc_request_destroy(poll_timeout_request);

  gzc_rpc_request_t *capacity_requests[15] = {0};
  for (size_t i = 0; i < 15u && rc == GZC_OK; i++) {
    rc = gzc_rpc_request_start(
        client,
        0u,
        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
        gzc_str_from_parts((const char *)params.data, params.len),
        1000, NULL,
        &capacity_requests[i]);
  }
  gzc_rpc_request_t *overflow_request = NULL;
  if (expect(rc == GZC_OK, "15 concurrent unary request handles coexist") !=
          0 ||
      expect(
          gzc_rpc_request_start(
              client,
              0u,
              gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
              gzc_str_from_parts((const char *)params.data, params.len),
              1000, NULL,
              &overflow_request) == GZC_ERR_CHANNEL_LIMIT &&
              overflow_request == NULL,
          "unary request capacity reports channel limit") != 0) {
    return 1;
  }
  gzc_rpc_request_cancel(capacity_requests[0]);
  gzc_rpc_request_destroy(capacity_requests[0]);
  capacity_requests[0] = NULL;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &capacity_requests[0]);
  if (expect(rc == GZC_OK, "cancelled unary request releases its channel slot") !=
      0) {
    return 1;
  }
  clock.instant_ms += 1001;
  rc = gzc_client_poll(client, 0);
  if (expect(
          rc == GZC_OK &&
              gzc_rpc_request_result(
                  capacity_requests[0], &async_response_first) ==
                  GZC_ERR_TIMEOUT,
          "client polling expires unattended unary requests") != 0) {
    return 1;
  }
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000, NULL,
      &overflow_request);
  if (expect(
          rc == GZC_OK && overflow_request != NULL,
          "poll-expired unary requests release channel capacity before result inspection") !=
      0) {
    return 1;
  }
  for (size_t i = 0; i < 15u; i++) {
    gzc_rpc_request_destroy(capacity_requests[i]);
  }
  gzc_rpc_request_destroy(overflow_request);
  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO;

  gzc_buf_t list_payload;
  gzc_buf_init(&list_payload);
  rc = append_test_proto_varint(platform, &list_payload, 1, 0);
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(platform, &list_payload, 2, NULL, 0);
  }
  if (rc == GZC_OK) {
    rc = append_test_proto_bytes(platform, &list_payload, 2, NULL, 0);
  }
  if (expect(rc == GZC_OK, "build repeated list payload") != 0) {
    gzc_buf_free(&list_payload, platform);
    return 1;
  }
  size_t model_items = 0;
  gizclaw_rpc_v1_ModelListResponse model_list = gizclaw_rpc_v1_ModelListResponse_init_zero;
  model_list.items.funcs.decode = count_repeated_message;
  model_list.items.arg = &model_items;
  rc = decode_test_pb_message(
      gzc_str_from_parts((const char *)list_payload.data, list_payload.len),
      gizclaw_rpc_v1_ModelListResponse_fields,
      &model_list);
  if (expect(rc == GZC_OK, "decode repeated list payload") != 0) {
    gzc_buf_free(&list_payload, platform);
    return 1;
  }
  if (expect(model_items == 2, "repeated payload decodes all entries") != 0) {
    gzc_buf_free(&list_payload, platform);
    return 1;
  }
  gzc_buf_free(&list_payload, platform);

  fake_webrtc.response_mode = FAKE_RESPONSE_BINARY_STREAM;
  stream_count_t stream_count;
  memset(&stream_count, 0, sizeof(stream_count));
  rc = test_rpc_call_stream(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      gzc_str_from_parts((const char *)params.data, params.len),
      count_stream_frame,
      &stream_count);
  if (expect(rc == GZC_OK, "rpc call stream") != 0) {
    return 1;
  }
  if (expect(stream_count.envelope_count == 1 &&
                 stream_count.frame_count == 2 &&
                 stream_count.binary_bytes == 3 &&
                 stream_count.eos_count == 1,
             "stream frames and terminal eos counted") != 0) {
    return 1;
  }

  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO_OVERSIZED_CONTINUATION;
  memset(&stream_count, 0, sizeof(stream_count));
  rc = test_rpc_call_stream(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      gzc_str_from_parts((const char *)params.data, params.len),
      count_stream_frame,
      &stream_count);
  if (expect(rc == GZC_ERR_RPC, "rpc stream rejects oversized continuation response") != 0) {
    return 1;
  }

  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO_ERROR;
  stream_error_t stream_error;
  memset(&stream_error, 0, sizeof(stream_error));
  rc = test_rpc_call_stream(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      gzc_str_from_parts((const char *)params.data, params.len),
      capture_stream_error_frame,
      &stream_error);
  if (expect(rc == GZC_OK, "rpc call stream returns ok with delivered error envelope") != 0) {
    return 1;
  }
  if (expect(
          stream_error.frame_count == 1 && stream_error.eos_count == 1 &&
              stream_error.has_error && stream_error.code == 7 &&
              stream_error.message_ok,
          "stream error envelope and terminal eos delivered to callback") != 0) {
    return 1;
  }
  fake_webrtc.response_mode = FAKE_RESPONSE_PROTO;

  rc = test_rpc_call_stream(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      gzc_str_from_parts((const char *)params.data, params.len),
      block_stream_frame,
      NULL);
  if (expect(
          rc == GZC_ERR_RPC,
          "stream callback cannot discard a frame with would-block") != 0) {
    return 1;
  }

  if (test_rpc_completion_callbacks(
          client,
          &fake_webrtc,
          gzc_str_from_parts((const char *)params.data, params.len)) != 0) {
    return 1;
  }

  const uint8_t telemetry_payload[] = {0x01, 0x02, 0x03};
  const uint8_t opus_payload[] = {0xf8, 0x55};
  int send_calls_before_opus = fake_webrtc.send_calls;
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      opus_payload,
      sizeof(opus_payload));
  if (expect(
          rc == GZC_OK && fake_webrtc.opus_send_count == 1 &&
              fake_webrtc.send_calls == send_calls_before_opus &&
              fake_webrtc.opus_sent.len == sizeof(opus_payload) &&
              memcmp(fake_webrtc.opus_sent.data, opus_payload,
                     sizeof(opus_payload)) == 0,
          "Opus packet uses media RTP extension only") != 0) {
    return 1;
  }
  fake_webrtc.opus_send_result = GZC_ERR_WOULD_BLOCK;
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      opus_payload,
      sizeof(opus_payload));
  fake_webrtc.opus_send_result = GZC_OK;
  if (expect(rc == GZC_ERR_WOULD_BLOCK &&
                 fake_webrtc.opus_send_count == 1,
             "Opus send preserves backend backpressure") != 0) {
    return 1;
  }
  const uint8_t one_byte_opus[] = {0xf8};
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      one_byte_opus,
      sizeof(one_byte_opus));
  if (expect(rc == GZC_OK,
             "accept one-byte Opus packet") != 0) {
    return 1;
  }
  uint8_t max_opus[GZC_OPUS_MAX_PACKET_SIZE];
  memset(max_opus, 0, sizeof(max_opus));
  max_opus[0] = 0xf8;
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      max_opus,
      sizeof(max_opus));
  if (expect(rc == GZC_OK,
             "accept maximum-size Opus packet") != 0) {
    return 1;
  }
  uint8_t oversized_opus[GZC_OPUS_MAX_PACKET_SIZE + 1u];
  memset(oversized_opus, 0, sizeof(oversized_opus));
  oversized_opus[0] = 0xf8;
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      oversized_opus,
      sizeof(oversized_opus));
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject oversized Opus packet") != 0) {
    return 1;
  }
  rc = gzc_client_set_webrtc_media(client, &media);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject late media registration") != 0) {
    return 1;
  }
  rc = gzc_client_set_opus_rx_capacity(client, 32u);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject late Opus receive ring changes") != 0) {
    return 1;
  }
  rc = gzc_client_send_packet(
      client, GZC_PROTOCOL_OPUS_PACKET, NULL, 0u);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject empty Opus packet") != 0) {
    return 1;
  }
  const uint8_t invalid_count_opus[] = {0xfb, 0x00};
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      invalid_count_opus,
      sizeof(invalid_count_opus));
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject invalid Opus frame count") != 0) {
    return 1;
  }
  const uint8_t overlong_opus[] = {0x03, 0x0d};
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      overlong_opus,
      sizeof(overlong_opus));
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT,
             "reject Opus duration over 120 ms") != 0) {
    return 1;
  }
  memcpy(fake_webrtc.pending_opus, opus_payload, sizeof(opus_payload));
  fake_webrtc.pending_opus_len = sizeof(opus_payload);
  gzc_buf_t received_opus_payload;
  gzc_buf_init(&received_opus_payload);
  uint8_t received_opus_protocol = 0;
  rc = gzc_client_read_packet(
      client, 100, &received_opus_protocol, &received_opus_payload);
  if (expect(
          rc == GZC_OK &&
              received_opus_protocol == GZC_PROTOCOL_OPUS_PACKET &&
              received_opus_payload.len == sizeof(opus_payload) &&
              memcmp(received_opus_payload.data, opus_payload,
                     sizeof(opus_payload)) == 0,
          "poll-dispatched remote Opus returns through read_packet") != 0) {
    gzc_buf_free(&received_opus_payload, platform);
    return 1;
  }
  gzc_buf_free(&received_opus_payload, platform);

  fake_webrtc.opus_callback(
      fake_webrtc.opus_callback_userdata,
      &fake_webrtc.peer,
      opus_payload,
      sizeof(opus_payload));
  uint8_t fixed_opus_payload[GZC_OPUS_MAX_PACKET_SIZE];
  size_t fixed_opus_len = 0u;
  rc = gzc_client_read_packet_into(
      client,
      0,
      &received_opus_protocol,
      fixed_opus_payload,
      1u,
      &fixed_opus_len);
  if (expect(
          rc == GZC_ERR_BUFFER_TOO_SMALL &&
              received_opus_protocol == GZC_PROTOCOL_OPUS_PACKET &&
              fixed_opus_len == sizeof(opus_payload),
          "fixed read reports required capacity without consuming Opus") != 0) {
    return 1;
  }
  rc = gzc_client_read_packet_into(
      client,
      0,
      &received_opus_protocol,
      fixed_opus_payload,
      sizeof(fixed_opus_payload),
      &fixed_opus_len);
  if (expect(
          rc == GZC_OK &&
              received_opus_protocol == GZC_PROTOCOL_OPUS_PACKET &&
              fixed_opus_len == sizeof(opus_payload) &&
              memcmp(fixed_opus_payload, opus_payload, fixed_opus_len) == 0,
          "fixed read copies queued Opus without allocation") != 0) {
    return 1;
  }
  fake_webrtc.opus_callback(
      fake_webrtc.opus_callback_userdata,
      &fake_webrtc.peer,
      opus_payload,
      sizeof(opus_payload));
  rc = gzc_client_discard_opus_rx(client);
  if (expect(rc == GZC_OK,
             "explicit Opus discard clears the receive ring") != 0) {
    return 1;
  }
  rc = gzc_client_read_packet_into(
      client,
      0,
      &received_opus_protocol,
      fixed_opus_payload,
      sizeof(fixed_opus_payload),
      &fixed_opus_len);
  if (expect(rc == GZC_ERR_TIMEOUT,
             "discarded Opus is not delivered later") != 0) {
    return 1;
  }

  const uint8_t direct_for_fairness[] = {0x40, 0xd0};
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata,
      &fake_webrtc.peer,
      &fake_webrtc.packet_channel,
      NULL,
      direct_for_fairness,
      sizeof(direct_for_fairness),
      false);
  fake_webrtc.opus_callback(
      fake_webrtc.opus_callback_userdata,
      &fake_webrtc.peer,
      opus_payload,
      sizeof(opus_payload));
  gzc_buf_init(&received_opus_payload);
  rc = gzc_client_read_packet_into(
      client,
      0,
      &received_opus_protocol,
      fixed_opus_payload,
      sizeof(fixed_opus_payload),
      &fixed_opus_len);
  if (expect(
          rc == GZC_OK && received_opus_protocol == 0x40 &&
              fixed_opus_len == 1u && fixed_opus_payload[0] == 0xd0,
          "fixed read handles Direct Packet before simultaneous Opus") != 0) {
    return 1;
  }
  rc = gzc_client_read_packet(
      client, 0, &received_opus_protocol, &received_opus_payload);
  if (expect(
          rc == GZC_OK &&
              received_opus_protocol == GZC_PROTOCOL_OPUS_PACKET,
          "simultaneous packet and Opus strictly alternate") != 0) {
    return 1;
  }
  gzc_buf_free(&received_opus_payload, platform);

  const uint8_t direct_during_opus_overflow[] = {0x40, 0xe1};
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata,
      &fake_webrtc.peer,
      &fake_webrtc.packet_channel,
      NULL,
      direct_during_opus_overflow,
      sizeof(direct_during_opus_overflow),
      false);
  for (uint16_t i = 0; i < 66u; i++) {
    const uint8_t queued_opus[] = {0xf8, (uint8_t)i};
    fake_webrtc.opus_callback(
        fake_webrtc.opus_callback_userdata,
        &fake_webrtc.peer,
        queued_opus,
        sizeof(queued_opus));
  }
  gzc_buf_init(&received_opus_payload);
  uint16_t overflow_opus_index = 0u;
  uint8_t overflow_direct_count = 0u;
  for (uint16_t i = 0; i < 65u; i++) {
    rc = gzc_client_read_packet(
        client, 0, &received_opus_protocol, &received_opus_payload);
    if (rc == GZC_OK &&
        received_opus_protocol == GZC_PROTOCOL_OPUS_PACKET) {
      if (expect(
              received_opus_payload.len == 2u &&
                  received_opus_payload.data[1] ==
                      (uint8_t)(overflow_opus_index + 2u),
              "Opus RX queue drops oldest and preserves newest") != 0) {
        return 1;
      }
      overflow_opus_index++;
    } else if (
        rc == GZC_OK && received_opus_protocol == 0x40 &&
        received_opus_payload.len == 1u &&
        received_opus_payload.data[0] == 0xe1) {
      overflow_direct_count++;
    } else {
      (void)expect(false, "Opus overflow returned unexpected packet");
      return 1;
    }
  }
  if (expect(
          overflow_opus_index == 64u && overflow_direct_count == 1u,
          "Opus overflow never evicts Direct Packet") != 0) {
    return 1;
  }
  fail_next_realloc = true;
  fake_webrtc.opus_callback(
      fake_webrtc.opus_callback_userdata,
      &fake_webrtc.peer,
      opus_payload,
      sizeof(opus_payload));
  rc = gzc_client_read_packet_into(
      client,
      0,
      &received_opus_protocol,
      fixed_opus_payload,
      sizeof(fixed_opus_payload),
      &fixed_opus_len);
  if (expect(
          rc == GZC_OK && fail_next_realloc &&
              received_opus_protocol == GZC_PROTOCOL_OPUS_PACKET &&
              fixed_opus_len == sizeof(opus_payload),
          "Opus callback and fixed read perform no packet allocation") != 0) {
    return 1;
  }
  fail_next_realloc = false;
  const uint8_t invalid_remote_opus[] = {0xfb, 0x00};
  fake_webrtc.opus_callback(
      fake_webrtc.opus_callback_userdata,
      &fake_webrtc.peer,
      invalid_remote_opus,
      sizeof(invalid_remote_opus));
  rc = gzc_client_read_packet(
      client, 0, &received_opus_protocol, &received_opus_payload);
  if (expect(rc == GZC_ERR_WEBRTC,
             "invalid remote Opus reports one WebRTC error") != 0) {
    return 1;
  }
  gzc_buf_free(&received_opus_payload, platform);

  rc = gzc_client_send_packet(client, GZC_PROTOCOL_TELEMETRY, telemetry_payload, sizeof(telemetry_payload));
  if (expect(rc == GZC_OK, "send telemetry packet") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.sent.len == sizeof(telemetry_payload) + 1 && fake_webrtc.sent.data[0] == GZC_PROTOCOL_TELEMETRY &&
                 memcmp(fake_webrtc.sent.data + 1, telemetry_payload, sizeof(telemetry_payload)) == 0,
             "telemetry packet is protocol-prefixed") != 0) {
    return 1;
  }
  size_t sent_len_before_reserved = fake_webrtc.sent.len;
  rc = gzc_client_send_packet(client, 0x11, telemetry_payload, sizeof(telemetry_payload));
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "reject legacy reserved telemetry protocol") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.sent.len == sent_len_before_reserved, "reserved telemetry protocol is not sent") != 0) {
    return 1;
  }
  rc = gzc_client_send_packet(client, 0x3f, telemetry_payload, sizeof(telemetry_payload));
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "reject reserved packet protocol") != 0) {
    return 1;
  }
  gzc_buf_t received_packet_payload;
  gzc_buf_init(&received_packet_payload);
  uint8_t received_protocol = 0;
  const uint8_t reserved_received_packet[] = {0x11, 0xaa};
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata,
      &fake_webrtc.peer,
      &fake_webrtc.packet_channel,
      NULL,
      reserved_received_packet,
      sizeof(reserved_received_packet),
      false);
  rc = gzc_client_read_packet(client, 0, &received_protocol, &received_packet_payload);
  if (expect(
          rc == GZC_ERR_TIMEOUT,
          "silently ignore received reserved packet protocol") != 0) {
    gzc_buf_free(&received_packet_payload, platform);
    return 1;
  }
  const uint8_t opus_data_channel_packet[] = {
      GZC_PROTOCOL_OPUS_PACKET, 0xf8, 0x55};
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata,
      &fake_webrtc.peer,
      &fake_webrtc.packet_channel,
      NULL,
      opus_data_channel_packet,
      sizeof(opus_data_channel_packet),
      false);
  rc = gzc_client_read_packet(
      client, 0, &received_protocol, &received_packet_payload);
  if (expect(
          rc == GZC_ERR_TIMEOUT,
          "silently ignore Opus on the Direct Packet channel") != 0) {
    gzc_buf_free(&received_packet_payload, platform);
    return 1;
  }
  const uint8_t valid_received_packet[] = {GZC_PROTOCOL_TELEMETRY, 0xbb, 0xcc};
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata,
      &fake_webrtc.peer,
      &fake_webrtc.packet_channel,
      NULL,
      valid_received_packet,
      sizeof(valid_received_packet),
      false);
  rc = gzc_client_read_packet(client, 0, &received_protocol, &received_packet_payload);
  if (expect(rc == GZC_OK && received_protocol == GZC_PROTOCOL_TELEMETRY &&
                 received_packet_payload.len == sizeof(valid_received_packet) - 1 &&
                 memcmp(received_packet_payload.data, valid_received_packet + 1, received_packet_payload.len) == 0,
             "read valid received telemetry packet") != 0) {
    gzc_buf_free(&received_packet_payload, platform);
    return 1;
  }
  gzc_buf_free(&received_packet_payload, platform);
  event_stream = NULL;
  rc = gzc_event_stream_open(client, 1000, &event_stream);
  if (rc == GZC_OK) {
    rc = gzc_event_stream_send(event_stream, &outbound_event);
  }
  if (expect(
          rc == GZC_OK,
          "Event remains usable after ignored Direct Packet protocols") != 0) {
    return 1;
  }
  gzc_event_stream_close(event_stream);
  event_stream = NULL;
  uint8_t *max_telemetry_payload = (uint8_t *)platform->malloc(platform->userdata, GZC_RPC_MAX_FRAME_SIZE);
  if (expect(max_telemetry_payload != NULL, "allocate max telemetry packet") != 0) {
    return 1;
  }
  memset(max_telemetry_payload, 0xa5, GZC_RPC_MAX_FRAME_SIZE);
  rc = gzc_client_send_packet(client, GZC_PROTOCOL_TELEMETRY, max_telemetry_payload, GZC_RPC_MAX_FRAME_SIZE - 1);
  if (expect(rc == GZC_OK, "send max telemetry packet") != 0) {
    platform->free(platform->userdata, max_telemetry_payload);
    return 1;
  }
  if (expect(fake_webrtc.sent.len == GZC_RPC_MAX_FRAME_SIZE && fake_webrtc.sent.data[0] == GZC_PROTOCOL_TELEMETRY,
             "max telemetry packet includes protocol byte") != 0) {
    platform->free(platform->userdata, max_telemetry_payload);
    return 1;
  }
  rc = gzc_client_send_packet(client, GZC_PROTOCOL_TELEMETRY, max_telemetry_payload, GZC_RPC_MAX_FRAME_SIZE);
  platform->free(platform->userdata, max_telemetry_payload);
  if (expect(rc == GZC_ERR_RPC, "reject oversized telemetry packet") != 0) {
    return 1;
  }
  gzc_telemetry_ota_frame_t ota_frame = {0};
  ota_frame.sequence = 7;
  ota_frame.observed_at_unix_ms = 1234;
  ota_frame.observed_at_delta_ms = -2;
  ota_frame.ota.state = GZC_OTA_STATE_FAILED;
  ota_frame.ota.update_id = (gzc_str_t){.data = "ota-1", .len = 5};
  ota_frame.ota.has_target_version = true;
  ota_frame.ota.target_version = (gzc_str_t){.data = "2.0", .len = 3};
  ota_frame.ota.has_download_percent = true;
  ota_frame.ota.download_percent = 0;
  ota_frame.ota.has_error_code = true;
  ota_frame.ota.error_code = (gzc_str_t){.data = "E_DOWNLOAD", .len = 10};
  ota_frame.ota.has_error_message = true;
  ota_frame.ota.error_message = (gzc_str_t){.data = "timeout", .len = 7};
  const uint8_t expected_ota[] = {0x40, 0x08, 0x07, 0x10, 0xd2, 0x09, 0x1a, 0x39, 0x08, 0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 0x72, 0x2c, 0x08, 0x04, 0x12, 0x05, 0x6f, 0x74, 0x61, 0x2d, 0x31, 0x1a, 0x03, 0x32, 0x2e, 0x30, 0x21, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a, 0x0a, 0x45, 0x5f, 0x44, 0x4f, 0x57, 0x4e, 0x4c, 0x4f, 0x41, 0x44, 0x32, 0x07, 0x74, 0x69, 0x6d, 0x65, 0x6f, 0x75, 0x74};
  rc = gzc_client_send_ota_telemetry(client, &ota_frame);
  if (expect(rc == GZC_OK && fake_webrtc.sent.len == sizeof(expected_ota) &&
                 memcmp(fake_webrtc.sent.data, expected_ota, sizeof(expected_ota)) == 0,
             "OTA packet matches protoc including zero progress and negative delta") != 0)
    return 1;
  ota_frame.observed_at_unix_ms = 0;
  rc = gzc_client_send_ota_telemetry(client, &ota_frame);
  if (expect(rc == GZC_OK && ota_frame.observed_at_unix_ms == 0,
             "OTA send stamps a copy") != 0)
    return 1;
  ota_frame.ota.update_id.data = NULL;
  rc = gzc_client_send_ota_telemetry(client, &ota_frame);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "OTA rejects nonempty null string") != 0)
    return 1;
  gzc_telemetry_frame_t empty_telemetry_frame;
  memset(&empty_telemetry_frame, 0, sizeof(empty_telemetry_frame));
  rc = gzc_client_send_telemetry(client, &empty_telemetry_frame);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "reject empty telemetry frame") != 0) {
    return 1;
  }
  gzc_telemetry_observation_t observation;
  memset(&observation, 0, sizeof(observation));
  observation.kind = GZC_TELEMETRY_OBSERVATION_BATTERY;
  observation.battery.has_percent = true;
  observation.battery.percent = 77;
  gzc_telemetry_frame_t telemetry_frame;
  memset(&telemetry_frame, 0, sizeof(telemetry_frame));
  telemetry_frame.sequence = 7;
  telemetry_frame.observations = &observation;
  telemetry_frame.observation_count = 1;
  if (expect(telemetry_frame.observations[0].battery.percent == 77, "telemetry public structs are usable") != 0) {
    return 1;
  }
  rc = gzc_client_send_telemetry(client, &telemetry_frame);
  if (expect(rc == GZC_OK, "send encoded telemetry frame") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.sent.len > 1 && fake_webrtc.sent.data[0] == GZC_PROTOCOL_TELEMETRY,
             "encoded telemetry packet is protocol-prefixed") != 0) {
    return 1;
  }
  if (expect(telemetry_frame.observed_at_unix_ms == 0, "send telemetry does not mutate frame timestamp") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.sent.len > 4 && fake_webrtc.sent.data[3] == 0x10,
             "send telemetry stamps observed_at_unix_ms") != 0) {
    return 1;
  }

  memset(&observation, 0, sizeof(observation));
  observation.kind = GZC_TELEMETRY_OBSERVATION_AUDIOPLAYER;
  observation.audioplayer.state = gzc_str_from_cstr("playing");
  observation.audioplayer.has_current_index = true;
  observation.audioplayer.position_ms = UINT64_C(4294967296);
  observation.audioplayer.repeat = gzc_str_from_cstr("all");
  observation.audioplayer.playlist_length = 1;
  observation.audioplayer.playlist_revision = 3;
  telemetry_frame.sequence = 0;
  gzc_buf_t player_wire;
  gzc_buf_init(&player_wire);
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &player_wire);
  const uint8_t player_golden[] = {0x1a, 0x1c, 0x7a, 0x1a, 0x0a, 0x07, 'p', 'l', 'a', 'y', 'i', 'n', 'g', 0x10, 0, 0x18, 0x80, 0x80, 0x80, 0x80, 0x10, 0x2a, 3, 'a', 'l', 'l', 0x30, 1, 0x38, 3};
  bool player_matches = rc == GZC_OK && player_wire.len == sizeof(player_golden) && memcmp(player_wire.data, player_golden, sizeof(player_golden)) == 0;
  gzc_buf_free(&player_wire, platform);
  if (expect(player_matches, "audioplayer telemetry protobuf golden") != 0)
    return 1;

  memset(&observation, 0, sizeof(observation));
  observation.kind = GZC_TELEMETRY_OBSERVATION_NETWORK;
  observation.network.has_rat = true;
  observation.network.rat = gzc_str_from_cstr("lte");
  observation.network.has_imei = true;
  observation.network.imei = gzc_str_from_cstr("490154203237518");
  observation.network.has_imsi = true;
  observation.network.imsi = gzc_str_from_cstr("460001");
  gzc_buf_t network_wire;
  gzc_buf_init(&network_wire);
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &network_wire);
  const uint8_t network_golden[] = {0x1a, 0x20, 0x62, 0x1e, 0x1a, 3, 'l', 't', 'e', 0x32, 15, '4', '9', '0', '1', '5', '4', '2', '0', '3', '2', '3', '7', '5', '1', '8', 0x3a, 6, '4', '6', '0', '0', '0', '1'};
  bool network_matches = rc == GZC_OK && network_wire.len == sizeof(network_golden) && memcmp(network_wire.data, network_golden, sizeof(network_golden)) == 0;
  gzc_buf_free(&network_wire, platform);
  if (expect(network_matches, "network imei/imsi telemetry protobuf golden") != 0)
    return 1;
  observation.network.rat = gzc_str_from_cstr("WiFi");
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &network_wire);
  gzc_buf_free(&network_wire, platform);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "network identity rejected on wifi observation") != 0)
    return 1;
  observation.network.rat = gzc_str_from_cstr("lte");
  observation.network.imei = gzc_str_from_cstr("49015420323751");
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &network_wire);
  gzc_buf_free(&network_wire, platform);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "network imei must be 15 digits") != 0)
    return 1;
  observation.network.imei = gzc_str_from_cstr("490154203237518");
  observation.network.imsi = gzc_str_from_cstr("46000");
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &network_wire);
  gzc_buf_free(&network_wire, platform);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "network imsi must be at least 6 digits") != 0)
    return 1;

  // Activity rides in observation field 16 and validates its id and detail
  // before any bytes are written, so a bad value cannot reach the Server.
  memset(&observation, 0, sizeof(observation));
  observation.kind = GZC_TELEMETRY_OBSERVATION_ACTIVITY;
  observation.activity.activity = gzc_str_from_cstr("audioplayer");
  observation.activity.has_detail = true;
  observation.activity.detail = gzc_str_from_cstr("Track 3");
  gzc_buf_t activity_wire;
  gzc_buf_init(&activity_wire);
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &activity_wire);
  const uint8_t activity_golden[] = {0x1a, 0x19, 0x82, 0x01, 0x16, 0x0a, 0x0b, 'a', 'u', 'd', 'i', 'o', 'p', 'l', 'a', 'y', 'e', 'r', 0x12, 0x07, 'T', 'r', 'a', 'c', 'k', ' ', '3'};
  bool activity_matches = rc == GZC_OK && activity_wire.len == sizeof(activity_golden) && memcmp(activity_wire.data, activity_golden, sizeof(activity_golden)) == 0;
  gzc_buf_free(&activity_wire, platform);
  if (expect(activity_matches, "activity telemetry protobuf golden") != 0)
    return 1;
  observation.activity.has_detail = false;
  observation.activity.activity = gzc_str_from_cstr("AudioPlayer");
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &activity_wire);
  gzc_buf_free(&activity_wire, platform);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "activity rejects uppercase ids") != 0)
    return 1;
  observation.activity.activity = gzc_str_from_cstr("-chat");
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &activity_wire);
  gzc_buf_free(&activity_wire, platform);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "activity rejects a leading separator") != 0)
    return 1;
  observation.activity.activity = gzc_str_from_cstr("");
  rc = gzc_telemetry_encode_frame(&telemetry_frame, platform, &activity_wire);
  gzc_buf_free(&activity_wire, platform);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "activity rejects an empty id") != 0)
    return 1;

  gzc_buf_t large_params;
  gzc_buf_init(&large_params);
  const char quote = '"';
  const char x = 'x';
  rc = gzc_buf_append(&large_params, platform, &quote, 1);
  for (size_t i = 0; rc == GZC_OK && i < 70000; i++) {
    rc = gzc_buf_append(&large_params, platform, &x, 1);
  }
  if (rc == GZC_OK) {
    rc = gzc_buf_append(&large_params, platform, &quote, 1);
  }
  if (expect(rc == GZC_OK, "build large params") != 0) {
    return 1;
  }
  rc = test_rpc_call(
      client,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)large_params.data, large_params.len),
      &response);
  if (expect(rc == GZC_OK, "send oversized protobuf request envelope as continuation frames") != 0) {
    gzc_buf_free(&large_params, platform);
    return 1;
  }
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &sent_frame);
  if (expect(rc == GZC_OK && sent_frame.type == GZC_RPC_FRAME_TEXT, "oversized request starts with text continuation frame") != 0) {
    gzc_buf_free(&large_params, platform);
    return 1;
  }
  if (expect(response.result_payload.len > 0, "oversized rpc call captured result payload") != 0) {
    gzc_buf_free(&large_params, platform);
    return 1;
  }
  gzc_buf_free(&large_params, platform);

  gzc_buf_t invalid_envelope;
  gzc_buf_init(&invalid_envelope);
  rc = gzc_rpc_encode_request_envelope(
      platform,
      gzc_str_from_parts(NULL, 1),
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_cstr("{}"),
      &invalid_envelope);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "reject invalid request id string") != 0) {
    gzc_buf_free(&invalid_envelope, platform);
    return 1;
  }
  rc = gzc_rpc_encode_request_envelope(
      platform,
      gzc_str_from_cstr("1"),
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts(NULL, 1),
      &invalid_envelope);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "reject invalid params payload string") != 0) {
    gzc_buf_free(&invalid_envelope, platform);
    return 1;
  }
  gzc_buf_free(&invalid_envelope, platform);
  gzc_rpc_response_t invalid_response;
  rc = gzc_rpc_decode_response_envelope(gzc_str_from_parts(NULL, 1), &invalid_response);
  if (expect(rc == GZC_ERR_INVALID_ARGUMENT, "reject invalid response payload string") != 0) {
    return 1;
  }

  gzc_str_t raw_nested;
  rc = gzc_json_find_field(
      gzc_str_from_cstr("{\"result\":{\"items\":[{\"id\":\"a\"}],\"ok\":true},\"id\":\"1\"}"),
      "result",
      &raw_nested);
  if (expect(rc == GZC_OK && raw_nested.len > 10, "find nested result raw json") != 0) {
    return 1;
  }

  gzc_str_t escaped;
  rc = gzc_json_parse_string(gzc_str_from_cstr("\"a\\nb\""), &escaped);
  if (expect(rc == GZC_ERR_UNSUPPORTED, "escaped string is not silently decoded") != 0) {
    return 1;
  }
  int32_t too_big = 0;
  rc = gzc_json_parse_i32(gzc_str_from_cstr("2147483648"), &too_big);
  if (expect(rc == GZC_ERR_JSON, "i32 overflow rejected") != 0) {
    return 1;
  }

  gzc_buf_t encoded_binary;
  gzc_buf_init(&encoded_binary);
  const uint8_t binary_payload[] = {0x00, 0xff, 0x10};
  gzc_rpc_frame_t binary_frame;
  memset(&binary_frame, 0, sizeof(binary_frame));
  binary_frame.type = GZC_RPC_FRAME_BINARY;
  binary_frame.data = binary_payload;
  binary_frame.len = sizeof(binary_payload);
  rc = gzc_rpc_frame_encode(platform, &binary_frame, &encoded_binary);
  if (expect(rc == GZC_OK, "encode binary frame") != 0) {
    return 1;
  }
  gzc_rpc_frame_t decoded_binary;
  rc = gzc_rpc_frame_decode(encoded_binary.data, encoded_binary.len, &decoded_binary);
  if (expect(rc == GZC_OK && decoded_binary.type == GZC_RPC_FRAME_BINARY &&
                 decoded_binary.len == sizeof(binary_payload) && memcmp(decoded_binary.data, binary_payload, sizeof(binary_payload)) == 0,
             "decode binary frame") != 0) {
    return 1;
  }
  const uint8_t trailing = 0;
  rc = gzc_buf_append(&encoded_binary, platform, &trailing, 1);
  if (expect(rc == GZC_OK, "append trailing byte") != 0) {
    return 1;
  }
  rc = gzc_rpc_frame_decode(encoded_binary.data, encoded_binary.len, &decoded_binary);
  if (expect(rc == GZC_ERR_RPC, "reject trailing frame bytes") != 0) {
    return 1;
  }
  uint8_t bad_eos[] = {1, 0, 0, 0, 0};
  rc = gzc_rpc_frame_decode(bad_eos, sizeof(bad_eos), &decoded_binary);
  if (expect(rc == GZC_ERR_RPC, "reject eos with payload") != 0) {
    return 1;
  }
  gzc_buf_free(&encoded_binary, platform);

  if (expect(GZC_RPC_MAX_INBOUND_CHANNELS == 4u, "inbound RPC channel limit") != 0) {
    return 1;
  }
  if (expect(gzc_client_poll(NULL, 0) == GZC_ERR_INVALID_ARGUMENT, "poll rejects null client") != 0) {
    return 1;
  }

  if (test_lua_stream(client, &fake_webrtc, &lua_stream) != 0)
    return 1;
  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_t inbound_request;
  gzc_buf_t inbound_framed;
  gzc_buf_init(&inbound_request);
  gzc_buf_init(&inbound_framed);
  rc = gzc_rpc_encode_request_envelope(
      platform,
      gzc_str_from_cstr("server-ping"),
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      &inbound_request);
  if (rc == GZC_OK) {
    size_t split = inbound_request.len / 2;
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_TEXT,
                           inbound_request.data, split);
    if (rc == GZC_OK) {
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_TEXT,
                             inbound_request.data + split,
                             inbound_request.len - split);
    }
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
  }
  if (expect(rc == GZC_OK, "build continued inbound ping request") != 0) {
    return 1;
  }
  gzc_buf_reset(&fake_webrtc.sent);
  int close_count_before_ping = fake_webrtc.close_count;
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (expect(rc == GZC_OK, "poll serves inbound ping") != 0) {
    return 1;
  }
  size_t inbound_frame_size = first_frame_size(&fake_webrtc.sent);
  gzc_rpc_frame_t inbound_frame;
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, inbound_frame_size, &inbound_frame);
  if (expect(rc == GZC_OK && inbound_frame.type == GZC_RPC_FRAME_BINARY,
             "inbound ping response envelope") != 0) {
    return 1;
  }
  gzc_rpc_response_t inbound_response;
  rc = gzc_rpc_decode_response_envelope(
      gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len),
      &inbound_response);
  if (expect(rc == GZC_OK && str_eq_cstr(inbound_response.id, "server-ping") &&
                 !inbound_response.has_error,
             "inbound ping response preserves id") != 0) {
    return 1;
  }
  gizclaw_rpc_v1_PingResponse inbound_ping = gizclaw_rpc_v1_PingResponse_init_zero;
  rc = decode_test_pb_message(
      inbound_response.result_payload,
      gizclaw_rpc_v1_PingResponse_fields,
      &inbound_ping);
  if (expect(rc == GZC_OK && inbound_ping.server_time > 0,
             "inbound ping response payload") != 0) {
    return 1;
  }
  size_t eos_offset = inbound_frame_size;
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data + eos_offset,
                            fake_webrtc.sent.len - eos_offset, &inbound_frame);
  if (expect(rc == GZC_OK && inbound_frame.type == GZC_RPC_FRAME_EOS,
             "inbound ping response eos") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.close_count == close_count_before_ping + 1 &&
                 fake_webrtc.last_closed == &fake_webrtc.remote_channels[0],
             "completed inbound ping releases its channel slot") != 0) {
    return 1;
  }

  /* A caller may time out and close this RPC while its device handler runs.
     A failed late response closes only that channel; the Peer stays usable. */
  announce_remote_rpc(&fake_webrtc, 0);
  fake_webrtc.fail_send_call = fake_webrtc.send_calls + 1;
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  fake_webrtc.fail_send_call = 0;
  if (expect(rc == GZC_OK, "late inbound response failure preserves Peer poll") != 0) {
    return 1;
  }
  announce_remote_rpc(&fake_webrtc, 0);
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  if (expect(gzc_client_poll(client, 0) == GZC_OK,
             "Peer serves another RPC after a failed late response") != 0) {
    return 1;
  }

  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&inbound_request);
  gzc_buf_reset(&inbound_framed);
  gzc_buf_reset(&fake_webrtc.sent);
  rc = gzc_rpc_encode_request_envelope(
      platform, gzc_str_from_cstr("mhs-read"),
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ,
      gzc_str_from_parts("", 0), &inbound_request);
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                           inbound_request.data, inbound_request.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL,
                           0);
  }
  if (expect(rc == GZC_OK, "build inbound mhs-read request") != 0) {
    return 1;
  }
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL, inbound_framed.data,
      inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (expect(rc == GZC_OK, "poll dispatches inbound mhs-read") != 0) {
    return 1;
  }
  inbound_frame_size = first_frame_size(&fake_webrtc.sent);
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, inbound_frame_size,
                            &inbound_frame);
  if (rc == GZC_OK) {
    rc = gzc_rpc_decode_response_envelope(
        gzc_str_from_parts((const char *)inbound_frame.data,
                           inbound_frame.len),
        &inbound_response);
  }
  if (expect(rc == GZC_OK && !inbound_response.has_error &&
                 inbound_response.result_payload.len == 2u &&
                 (uint8_t)inbound_response.result_payload.data[0] == 0x0au &&
                 (uint8_t)inbound_response.result_payload.data[1] == 0x00u &&
                 rpc_provider.call_count == 1 &&
                 rpc_provider.method ==
                     gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ &&
                 rpc_provider.last_payload_len == 0u,
             "inbound mhs-read dispatches configured provider") != 0) {
    return 1;
  }
  close_remote_rpc(&fake_webrtc, 0);

  if (test_device_control_payload_bounds() != 0) {
    return 1;
  }
  if (test_social_profile_payload_bounds() != 0) {
    return 1;
  }
  /* Wi-Fi scan is absent. Uninstall covers valid, malformed and repeated calls. */
  for (int step = 1; step <= 24; step++) {
    const int tool = step <= 21 ? step : gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_LUA_APP_UNINSTALL;
    gzc_buf_t params;
    gzc_buf_t invoke;
    gzc_buf_init(&params);
    gzc_buf_init(&invoke);
    if (tool == gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_DEVICE_FIND) {
      rc = append_test_proto_varint(platform, &params, 1, 8000);
      if (expect(rc == GZC_OK, "encode find duration") != 0)
        return 1;
    }
    if (tool == gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_LUA_APP_UNINSTALL) {
      const char *id = step == 23 ? "demo\n" : "demo";
      rc = append_test_proto_bytes(platform, &params, 1, (const uint8_t *)id, strlen(id));
      if (expect(rc == GZC_OK, "encode uninstall identity") != 0)
        return 1;
    }
    rc = append_test_proto_varint(platform, &invoke, 1, (uint64_t)tool);
    if (rc == GZC_OK)
      rc = append_test_proto_bytes(platform, &invoke, 2, params.data, params.len);
    if (expect(rc == GZC_OK, "encode tool invoke") != 0)
      return 1;
    announce_remote_rpc(&fake_webrtc, 0);
    gzc_buf_reset(&inbound_request);
    gzc_buf_reset(&inbound_framed);
    gzc_buf_reset(&fake_webrtc.sent);
    rc = gzc_rpc_encode_request_envelope(platform, gzc_str_from_cstr("tool"),
                                         gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_INVOKE,
                                         gzc_str_from_parts((const char *)invoke.data, invoke.len), &inbound_request);
    if (rc == GZC_OK)
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY, inbound_request.data, inbound_request.len);
    if (rc == GZC_OK)
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
    if (expect(rc == GZC_OK, "build invoke exchange") != 0)
      return 1;
    const int before = rpc_provider.call_count;
    fake_webrtc.callbacks.on_channel_message(fake_webrtc.callbacks.userdata,
                                             &fake_webrtc.peer, &fake_webrtc.remote_channels[0], NULL,
                                             inbound_framed.data, inbound_framed.len, false);
    rc = gzc_client_poll(client, 0);
    if (rc == GZC_OK)
      rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &inbound_frame);
    if (rc == GZC_OK)
      rc = gzc_rpc_decode_response_envelope(
          gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len), &inbound_response);
    if (step == 23) {
      if (expect(rc == GZC_OK && inbound_response.has_error && inbound_response.error.code == gizclaw_rpc_v1_StatusCode_STATUS_CODE_INVALID_ARGUMENT && rpc_provider.call_count == before, "invalid uninstall identity never reaches provider") != 0)
        return 1;
    } else if (tool == gizclaw_rpc_v1_ClientTool_CLIENT_TOOL_WIFI_SCAN) {
      if (expect(rc == GZC_OK && inbound_response.has_error &&
                     inbound_response.error.code == gizclaw_rpc_v1_StatusCode_STATUS_CODE_UNIMPLEMENTED &&
                     rpc_provider.call_count == before,
                 "uninstalled tool returns UNIMPLEMENTED") != 0)
        return 1;
    } else {
      /* Outer payload contains the inner response bytes 0a 00, including after
       * the provider overwrites its borrowed response buffer on return. */
      const uint8_t expected[] = {0x0a, 0x02, 0x0a, 0x00};
      if (expect(rc == GZC_OK && !inbound_response.has_error &&
                     rpc_provider.call_count == before + 1 && rpc_provider.method == tool &&
                     rpc_provider.last_payload_len == params.len &&
                     inbound_response.result_payload.len == sizeof(expected) &&
                     memcmp(inbound_response.result_payload.data, expected, sizeof(expected)) == 0,
                 "tool enum selects handler and wraps borrowed response") != 0)
        return 1;
    }
    close_remote_rpc(&fake_webrtc, 0);
    gzc_buf_free(&params, platform);
    gzc_buf_free(&invoke, platform);
  }

  const gizclaw_rpc_v1_RpcMethod discovery[] = {
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_LIST,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_RPC_METHODS_LIST,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_WRITE,
  };
  for (size_t i = 0; i < sizeof(discovery) / sizeof(discovery[0]); i++) {
    announce_remote_rpc(&fake_webrtc, 0);
    gzc_buf_reset(&inbound_request);
    gzc_buf_reset(&inbound_framed);
    gzc_buf_reset(&fake_webrtc.sent);
    rc = gzc_rpc_encode_request_envelope(platform, gzc_str_from_cstr("discovery"),
                                         discovery[i], gzc_str_from_parts("", 0), &inbound_request);
    if (rc == GZC_OK)
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY, inbound_request.data, inbound_request.len);
    if (rc == GZC_OK)
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
    if (expect(rc == GZC_OK, "build discovery exchange") != 0)
      return 1;
    fake_webrtc.callbacks.on_channel_message(fake_webrtc.callbacks.userdata,
                                             &fake_webrtc.peer, &fake_webrtc.remote_channels[0], NULL,
                                             inbound_framed.data, inbound_framed.len, false);
    rc = gzc_client_poll(client, 0);
    if (rc == GZC_OK)
      rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &inbound_frame);
    if (rc == GZC_OK)
      rc = gzc_rpc_decode_response_envelope(
          gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len), &inbound_response);
    if (expect(rc == GZC_OK && !inbound_response.has_error, "discovery response") != 0)
      return 1;
    if (discovery[i] == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_LIST) {
      gizclaw_rpc_v1_ClientToolV0ListResponse list = gizclaw_rpc_v1_ClientToolV0ListResponse_init_zero;
      rc = decode_test_pb_message(inbound_response.result_payload, gizclaw_rpc_v1_ClientToolV0ListResponse_fields, &list);
      if (expect(rc == GZC_OK && list.tools_count == installed_count, "list size equals installed tools") != 0)
        return 1;
      for (size_t j = 0; j < installed_count; j++) {
        if (expect(list.tools[j] == tool_handlers[j].tool, "list matches every installed handler") != 0)
          return 1;
      }
    } else if (discovery[i] == gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_RPC_METHODS_LIST) {
      gizclaw_rpc_v1_ClientRpcMethodsListResponse list = gizclaw_rpc_v1_ClientRpcMethodsListResponse_init_zero;
      const int expected[] = {1, 2, 139, 133, 134, 135, 136, 137};
      size_t seen = 0u;
      list.mhs_v0.funcs.decode = check_mhs_capability;
      list.mhs_v0.arg = &seen;
      rc = decode_test_pb_message(inbound_response.result_payload, gizclaw_rpc_v1_ClientRpcMethodsListResponse_fields, &list);
      if (expect(rc == GZC_OK && list.methods_count == 8, "method discovery includes installed stream provider") != 0 ||
          expect(seen == sizeof(mhs_discovery_expected) / sizeof(mhs_discovery_expected[0]),
                 "method discovery carries exact writable and read-only instances") != 0)
        return 1;
      for (size_t j = 0; j < 8; j++) {
        if (expect((int)list.methods[j] == expected[j], "method discovery uses registry numbers") != 0)
          return 1;
      }
    } else if (expect(rpc_provider.method == (int)discovery[i], "MHS write dispatches installed handler") != 0)
      return 1;
    close_remote_rpc(&fake_webrtc, 0);
  }

  /* The inner payload is a truncated varint. It must never reach the handler. */
  {
    const uint8_t malformed[] = {0x08, 0x04, 0x12, 0x01, 0x80};
    const int before = rpc_provider.call_count;
    announce_remote_rpc(&fake_webrtc, 0);
    gzc_buf_reset(&inbound_request);
    gzc_buf_reset(&inbound_framed);
    gzc_buf_reset(&fake_webrtc.sent);
    rc = gzc_rpc_encode_request_envelope(platform, gzc_str_from_cstr("malformed-tool"),
                                         gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_TOOL_V0_INVOKE,
                                         gzc_str_from_parts((const char *)malformed, sizeof(malformed)), &inbound_request);
    if (rc == GZC_OK)
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY, inbound_request.data, inbound_request.len);
    if (rc == GZC_OK)
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
    if (expect(rc == GZC_OK, "build malformed invoke") != 0)
      return 1;
    fake_webrtc.callbacks.on_channel_message(fake_webrtc.callbacks.userdata,
                                             &fake_webrtc.peer, &fake_webrtc.remote_channels[0], NULL, inbound_framed.data, inbound_framed.len, false);
    rc = gzc_client_poll(client, 0);
    if (rc == GZC_OK)
      rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, first_frame_size(&fake_webrtc.sent), &inbound_frame);
    if (rc == GZC_OK)
      rc = gzc_rpc_decode_response_envelope(gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len), &inbound_response);
    if (expect(rc == GZC_OK && inbound_response.has_error &&
                   inbound_response.error.code == gizclaw_rpc_v1_StatusCode_STATUS_CODE_INVALID_ARGUMENT &&
                   rpc_provider.call_count == before,
               "malformed invoke rejected before handler") != 0)
      return 1;
    close_remote_rpc(&fake_webrtc, 0);
  }

  gzc_buf_reset(&inbound_request);
  gzc_buf_reset(&inbound_framed);
  rc = gzc_rpc_encode_request_envelope(
      platform, gzc_str_from_cstr("mhs-read"),
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ,
      gzc_str_from_parts("", 0), &inbound_request);
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                           inbound_request.data, inbound_request.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL,
                           0);
  }
  if (expect(rc == GZC_OK, "restore inbound mhs-read request") != 0) {
    return 1;
  }

  rpc_provider.mode = FAKE_RPC_PROVIDER_ERROR;
  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&fake_webrtc.sent);
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL, inbound_framed.data,
      inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (expect(rc == GZC_OK, "poll dispatches provider error") != 0) {
    return 1;
  }
  inbound_frame_size = first_frame_size(&fake_webrtc.sent);
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, inbound_frame_size,
                            &inbound_frame);
  if (rc == GZC_OK) {
    rc = gzc_rpc_decode_response_envelope(
        gzc_str_from_parts((const char *)inbound_frame.data,
                           inbound_frame.len),
        &inbound_response);
  }
  if (expect(rc == GZC_OK && inbound_response.has_error &&
                 inbound_response.error.code ==
                     gizclaw_rpc_v1_StatusCode_STATUS_CODE_PERMISSION_DENIED &&
                 str_eq_cstr(inbound_response.error.message, "provider denied"),
             "provider error response copies borrowed message") != 0) {
    return 1;
  }
  close_remote_rpc(&fake_webrtc, 0);

  rpc_provider.mode = FAKE_RPC_PROVIDER_NO_RESPONSE;
  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&fake_webrtc.sent);
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL, inbound_framed.data,
      inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (expect(rc == GZC_OK, "poll handles provider without response") != 0) {
    return 1;
  }
  inbound_frame_size = first_frame_size(&fake_webrtc.sent);
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, inbound_frame_size,
                            &inbound_frame);
  if (rc == GZC_OK) {
    rc = gzc_rpc_decode_response_envelope(
        gzc_str_from_parts((const char *)inbound_frame.data,
                           inbound_frame.len),
        &inbound_response);
  }
  if (expect(rc == GZC_OK && inbound_response.has_error &&
                 inbound_response.error.code ==
                     gizclaw_rpc_v1_StatusCode_STATUS_CODE_INTERNAL,
             "provider must respond exactly once") != 0) {
    return 1;
  }
  close_remote_rpc(&fake_webrtc, 0);
  rpc_provider.mode = FAKE_RPC_PROVIDER_SUCCESS;

  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&fake_webrtc.sent);
  fake_webrtc.buffered_amount = GZC_SERVICE_WRITE_HIGH_WATER_DEFAULT;
  fake_webrtc.drain_on_poll = false;
  int close_count_before_deferred_timeout = fake_webrtc.close_count;
  int64_t deferred_unix_start = clock.unix_ms;
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  rc = gzc_client_poll(client, 37);
  if (expect(rc == GZC_OK && fake_webrtc.last_poll_timeout_ms == 0,
             "new deferred output requests an immediate poll") != 0) {
    return 1;
  }
  rc = gzc_client_poll(client, 37);
  if (expect(rc == GZC_OK && fake_webrtc.last_poll_timeout_ms == 37,
             "backpressured deferred output preserves the caller poll timeout") != 0) {
    return 1;
  }
  rc = gzc_client_poll(client, 60000);
  if (expect(rc == GZC_ERR_TIMEOUT && fake_webrtc.sent.len == 0 &&
                 fake_webrtc.last_poll_timeout_ms > 0 &&
                 fake_webrtc.last_poll_timeout_ms < config.write_timeout_ms &&
                 fake_webrtc.close_count == close_count_before_deferred_timeout + 1 &&
                 fake_webrtc.last_closed == &fake_webrtc.remote_channels[0],
             "blocked deferred output caps poll by its timeout and closes") != 0 ||
      expect(clock.unix_ms < deferred_unix_start,
             "deferred timeout ignores backward Unix clock movement") != 0) {
    return 1;
  }
  fake_webrtc.drain_on_poll = true;
  fake_webrtc.buffered_amount = 0;
  rc = GZC_OK;

  for (size_t i = 0; i < GZC_RPC_MAX_INBOUND_CHANNELS; i++) {
    announce_remote_rpc(&fake_webrtc, i);
  }
  int close_count_before_limit = fake_webrtc.close_count;
  announce_remote_rpc(&fake_webrtc, GZC_RPC_MAX_INBOUND_CHANNELS);
  if (expect(fake_webrtc.close_count == close_count_before_limit + 1 &&
                 fake_webrtc.last_closed ==
                     &fake_webrtc.remote_channels[GZC_RPC_MAX_INBOUND_CHANNELS],
             "fifth inbound RPC channel is rejected") != 0) {
    return 1;
  }
  for (size_t i = 0; i < GZC_RPC_MAX_INBOUND_CHANNELS; i++) {
    close_remote_rpc(&fake_webrtc, i);
  }

  gizclaw_rpc_v1_SpeedTestRequest speed_request = gizclaw_rpc_v1_SpeedTestRequest_init_zero;
  speed_request.up_content_length = 2;
  speed_request.down_content_length = 17 * 4096;
  gzc_buf_t speed_payload;
  gzc_buf_init(&speed_payload);
  size_t oversized_id_len = GZC_RPC_MAX_FRAME_SIZE;
  char *oversized_id = (char *)platform->malloc(platform->userdata, oversized_id_len);
  if (oversized_id == NULL) {
    return 1;
  }
  memset(oversized_id, 's', oversized_id_len);
  gzc_buf_reset(&inbound_request);
  gzc_buf_reset(&inbound_framed);
  rc = encode_test_pb_message(
      platform, gizclaw_rpc_v1_SpeedTestRequest_fields, &speed_request,
      &speed_payload);
  if (rc == GZC_OK) {
    rc = gzc_rpc_encode_request_envelope(
        platform, gzc_str_from_parts(oversized_id, oversized_id_len),
        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
        gzc_str_from_parts((const char *)speed_payload.data, speed_payload.len),
        &inbound_request);
  }
  for (size_t request_offset = 0;
       rc == GZC_OK && request_offset < inbound_request.len;) {
    size_t chunk = inbound_request.len - request_offset;
    if (chunk > GZC_RPC_MAX_FRAME_SIZE) {
      chunk = GZC_RPC_MAX_FRAME_SIZE;
    }
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_TEXT,
                           inbound_request.data + request_offset, chunk);
    request_offset += chunk;
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
  }
  const uint8_t upload_body[] = {0x01, 0x02};
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                           upload_body, sizeof(upload_body));
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
  }
  if (expect(rc == GZC_OK, "build inbound speed request") != 0) {
    return 1;
  }
  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&fake_webrtc.sent);
  int close_count_before_speed = fake_webrtc.close_count;
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (expect(rc == GZC_OK, "poll serves inbound full-duplex speed test") != 0) {
    return 1;
  }
  clock.instant_ms += config.write_timeout_ms - 4;
  for (size_t i = 0; i < 4 && fake_webrtc.close_count == close_count_before_speed; i++) {
    rc = gzc_client_poll(client, 0);
    if (expect(rc == GZC_OK,
               "each deferred response batch gets an independent timeout") != 0) {
      return 1;
    }
  }
  size_t offset = 0;
  size_t response_frames = 0;
  size_t download_bytes = 0;
  bool saw_response_delimiter = false;
  bool saw_response_eos = false;
  gzc_buf_t continued_response;
  gzc_buf_init(&continued_response);
  while (offset < fake_webrtc.sent.len) {
    size_t size = first_frame_size(&(gzc_buf_t){
        .data = fake_webrtc.sent.data + offset,
        .len = fake_webrtc.sent.len - offset,
        .cap = fake_webrtc.sent.len - offset});
    rc = gzc_rpc_frame_decode(fake_webrtc.sent.data + offset, size, &inbound_frame);
    if (rc != GZC_OK) {
      return 1;
    }
    response_frames++;
    if (!saw_response_delimiter && inbound_frame.type == GZC_RPC_FRAME_TEXT) {
      rc = gzc_buf_append(&continued_response, platform, inbound_frame.data, inbound_frame.len);
      if (rc != GZC_OK) {
        return 1;
      }
    } else if (!saw_response_delimiter && inbound_frame.type == GZC_RPC_FRAME_EOS) {
      saw_response_delimiter = true;
    } else if (saw_response_delimiter && inbound_frame.type == GZC_RPC_FRAME_BINARY) {
      download_bytes += inbound_frame.len;
    } else if (saw_response_delimiter && inbound_frame.type == GZC_RPC_FRAME_EOS) {
      saw_response_eos = true;
    } else {
      return 1;
    }
    offset += size;
  }
  rc = gzc_rpc_decode_response_envelope(
      gzc_str_from_parts((const char *)continued_response.data, continued_response.len),
      &inbound_response);
  if (expect(rc == GZC_OK && response_frames == 21 && saw_response_delimiter &&
                 saw_response_eos &&
                 download_bytes == (size_t)speed_request.down_content_length &&
                 !inbound_response.has_error &&
                 inbound_response.id.len == oversized_id_len &&
                 memcmp(inbound_response.id.data, oversized_id, oversized_id_len) == 0,
             "continued inbound speed response batches body frames and eos") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.close_count == close_count_before_speed + 1 &&
                 fake_webrtc.last_closed == &fake_webrtc.remote_channels[0],
             "completed inbound speed test releases its channel slot") != 0) {
    return 1;
  }
  gzc_buf_free(&continued_response, platform);
  platform->free(platform->userdata, oversized_id);
  close_remote_rpc(&fake_webrtc, 0);

  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&inbound_request);
  gzc_buf_reset(&inbound_framed);
  gzc_buf_reset(&fake_webrtc.sent);
  rc = gzc_rpc_encode_request_envelope(
      platform, gzc_str_from_cstr("unknown-method"),
      (gizclaw_rpc_v1_RpcMethod)999,
      gzc_str_from_parts((const char *)params.data, params.len),
      &inbound_request);
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                           inbound_request.data, inbound_request.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
  }
  if (expect(rc == GZC_OK, "build unknown inbound method") != 0) {
    return 1;
  }
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (rc != GZC_OK) {
    return 1;
  }
  inbound_frame_size = first_frame_size(&fake_webrtc.sent);
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, inbound_frame_size, &inbound_frame);
  if (rc == GZC_OK) {
    rc = gzc_rpc_decode_response_envelope(
        gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len),
        &inbound_response);
  }
  if (expect(rc == GZC_OK && inbound_response.has_error &&
                 inbound_response.error.code ==
                     gizclaw_rpc_v1_StatusCode_STATUS_CODE_UNIMPLEMENTED,
             "unknown inbound method returns method-not-found") != 0) {
    return 1;
  }
  close_remote_rpc(&fake_webrtc, 0);

  const gizclaw_rpc_v1_RpcMethod missing_payload_methods[] = {
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_SPEED_TEST_RUN,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ,
  };
  for (size_t i = 0; i < sizeof(missing_payload_methods) / sizeof(missing_payload_methods[0]); i++) {
    announce_remote_rpc(&fake_webrtc, 0);
    gzc_buf_reset(&inbound_request);
    gzc_buf_reset(&inbound_framed);
    gzc_buf_reset(&fake_webrtc.sent);
    rc = append_test_proto_bytes(
        platform, &inbound_request, 1, (const uint8_t *)"missing-payload",
        strlen("missing-payload"));
    if (rc == GZC_OK) {
      rc = append_test_proto_varint(
          platform, &inbound_request, 2, (uint64_t)missing_payload_methods[i]);
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                             inbound_request.data, inbound_request.len);
    }
    if (rc == GZC_OK) {
      rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
    }
    if (expect(rc == GZC_OK, "build missing-payload inbound request") != 0) {
      return 1;
    }
    fake_webrtc.callbacks.on_channel_message(
        fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
        &fake_webrtc.remote_channels[0], NULL,
        inbound_framed.data, inbound_framed.len, false);
    rc = gzc_client_poll(client, 0);
    if (rc != GZC_OK) {
      return 1;
    }
    inbound_frame_size = first_frame_size(&fake_webrtc.sent);
    rc = gzc_rpc_frame_decode(
        fake_webrtc.sent.data, inbound_frame_size, &inbound_frame);
    if (rc == GZC_OK) {
      rc = gzc_rpc_decode_response_envelope(
          gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len),
          &inbound_response);
    }
    if (expect(rc == GZC_OK && inbound_response.has_error &&
                   inbound_response.error.code ==
                       gizclaw_rpc_v1_StatusCode_STATUS_CODE_INVALID_ARGUMENT,
               "missing inbound payload returns invalid-params") != 0) {
      return 1;
    }
    close_remote_rpc(&fake_webrtc, 0);
  }

  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&inbound_request);
  gzc_buf_reset(&inbound_framed);
  gzc_buf_reset(&fake_webrtc.sent);
  rc = gzc_rpc_encode_request_envelope(
      platform, gzc_str_from_parts("", 0),
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      &inbound_request);
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                           inbound_request.data, inbound_request.len);
  }
  if (rc == GZC_OK) {
    rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_EOS, NULL, 0);
  }
  if (expect(rc == GZC_OK, "build empty-id inbound request") != 0) {
    return 1;
  }
  fake_webrtc.callbacks.on_channel_message(
      fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
      &fake_webrtc.remote_channels[0], NULL,
      inbound_framed.data, inbound_framed.len, false);
  rc = gzc_client_poll(client, 0);
  if (rc != GZC_OK) {
    return 1;
  }
  inbound_frame_size = first_frame_size(&fake_webrtc.sent);
  rc = gzc_rpc_frame_decode(fake_webrtc.sent.data, inbound_frame_size, &inbound_frame);
  if (rc == GZC_OK) {
    rc = gzc_rpc_decode_response_envelope(
        gzc_str_from_parts((const char *)inbound_frame.data, inbound_frame.len),
        &inbound_response);
  }
  if (expect(rc == GZC_OK && inbound_response.has_error &&
                 inbound_response.error.code ==
                     gizclaw_rpc_v1_StatusCode_STATUS_CODE_INVALID_ARGUMENT,
             "empty inbound request id returns invalid-request") != 0) {
    return 1;
  }
  close_remote_rpc(&fake_webrtc, 0);

  announce_remote_rpc(&fake_webrtc, 0);
  gzc_buf_reset(&inbound_framed);
  gzc_buf_reset(&fake_webrtc.sent);
  const uint8_t malformed_protobuf[] = {0xff};
  rc = append_test_frame(platform, &inbound_framed, GZC_RPC_FRAME_BINARY,
                         malformed_protobuf, sizeof(malformed_protobuf));
  int close_count_before_malformed = fake_webrtc.close_count;
  if (rc == GZC_OK) {
    fake_webrtc.callbacks.on_channel_message(
        fake_webrtc.callbacks.userdata, &fake_webrtc.peer,
        &fake_webrtc.remote_channels[0], NULL,
        inbound_framed.data, inbound_framed.len, false);
  }
  if (expect(rc == GZC_OK && fake_webrtc.close_count == close_count_before_malformed + 1 &&
                 fake_webrtc.sent.len == 0,
             "malformed inbound protobuf without id closes channel") != 0) {
    return 1;
  }
  close_remote_rpc(&fake_webrtc, 0);

  event_stream = NULL;
  rc = gzc_event_stream_open(client, 1000, &event_stream);
  if (expect(
          rc == GZC_OK && event_stream != NULL,
          "acquire Event handle before connection close") != 0) {
    return 1;
  }
  fake_webrtc.response_mode = FAKE_RESPONSE_DEFERRED_PROTO;
  gzc_rpc_request_t *client_lifetime_request = NULL;
  complete_log_t client_close_log;
  memset(&client_close_log, 0, sizeof(client_close_log));
  gzc_rpc_request_options_t client_close_options;
  memset(&client_close_options, 0, sizeof(client_close_options));
  client_close_options.on_complete = record_request_complete;
  client_close_options.complete_userdata = &client_close_log;
  rc = gzc_rpc_request_start(
      client,
      0u,
      gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
      gzc_str_from_parts((const char *)params.data, params.len),
      1000,
      &client_close_options,
      &client_lifetime_request);
  gzc_rpc_request_t *client_lifetime_sibling = NULL;
  if (rc == GZC_OK) {
    rc = gzc_rpc_request_start(
        client,
        0u,
        gizclaw_rpc_v1_RpcMethod_RPC_METHOD_ALL_PING,
        gzc_str_from_parts((const char *)params.data, params.len),
        1000,
        &client_close_options,
        &client_lifetime_sibling);
  }
  if (expect(
          rc == GZC_OK && client_lifetime_request != NULL &&
              client_lifetime_sibling != NULL &&
              client_close_log.count == 0,
          "pending unary requests exist before client destruction") != 0) {
    return 1;
  }
  gzc_rtc_opus_frame_cb late_opus_callback =
      fake_webrtc.opus_callback;
  void *late_opus_callback_userdata =
      fake_webrtc.opus_callback_userdata;
  fake_emit_channel_state(
      &fake_webrtc,
      &fake_webrtc.packet_channel,
      NULL,
      GZC_RTC_CHANNEL_CLOSED);
  fake_emit_channel_state(
      &fake_webrtc,
      &fake_webrtc.packet_channel,
      NULL,
      GZC_RTC_CHANNEL_CLOSED);
  const int peer_close_count_before_failure =
      fake_webrtc.peer_close_count;
  rc = gzc_client_poll(client, 0);
  if (expect(
          rc == GZC_ERR_CLOSED &&
              fake_webrtc.peer_close_count ==
                  peer_close_count_before_failure + 1 &&
              fake_webrtc.stale_close_count == 0,
          "mandatory packet failure closes the physical Peer") != 0) {
    return 1;
  }
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      (const uint8_t[]){0xf8, 0x55},
      2u);
  if (expect(
          rc == GZC_ERR_CLOSED,
          "closed mandatory packet channel stops the connection") != 0) {
    return 1;
  }
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_TELEMETRY,
      (const uint8_t[]){0x01},
      1u);
  if (expect(
          rc == GZC_ERR_CLOSED,
          "closed mandatory packet channel blocks direct packets") != 0) {
    return 1;
  }

  gzc_buf_free(&speed_payload, platform);
  gzc_buf_free(&inbound_request, platform);
  gzc_buf_free(&inbound_framed, platform);

  gzc_buf_free(&params, platform);
  gzc_buf_free(&fake_webrtc.sent, platform);
  gzc_buf_free(&fake_webrtc.outgoing, platform);
  gzc_buf_free(&fake_webrtc.native_sent, platform);
  gzc_buf_free(&fake_webrtc.opus_sent, platform);
  rc = gzc_client_close(client);
  if (expect(rc == GZC_OK && gzc_client_poll(client, 0) == GZC_ERR_CLOSED,
             "poll reports closed client") != 0) {
    return 1;
  }
  if (expect(
          gzc_rpc_request_result(
              client_lifetime_request, &response) == GZC_ERR_CLOSED &&
              gzc_rpc_request_result(
                  client_lifetime_sibling, &response) == GZC_ERR_CLOSED,
          "client close invalidates but does not free a unary request handle") !=
      0) {
    return 1;
  }
  bool close_notified_each =
      client_close_log.count == 2u && client_close_log.overflow == 0u;
  for (size_t i = 0; close_notified_each && i < 2u; i++) {
    const gzc_rpc_request_t *want =
        i == 0u ? client_lifetime_request : client_lifetime_sibling;
    bool found = false;
    for (size_t j = 0; !found && j < client_close_log.count; j++) {
      found = client_close_log.records[j].request == want &&
              client_close_log.records[j].status == GZC_ERR_CLOSED &&
              client_close_log.records[j].result_status == GZC_ERR_CLOSED;
    }
    close_notified_each = found;
  }
  if (expect(close_notified_each,
             "one client close notifies every pending request once") != 0) {
    return 1;
  }
  rc = gzc_client_close(client);
  if (expect(rc == GZC_OK && client_close_log.count == 2u,
             "repeated client close does not notify again") != 0) {
    return 1;
  }
  if (expect(fake_webrtc.opus_unregister_count == 2,
             "Opus callback unregistered before peer close") != 0) {
    return 1;
  }
  if (expect(
          gzc_event_stream_send(event_stream, &outbound_event) ==
              GZC_ERR_CLOSED,
          "client close invalidates a live Event access handle") != 0) {
    return 1;
  }
  gzc_event_stream_close(event_stream);
  event_stream = NULL;
  rc = gzc_client_send_packet(
      client,
      GZC_PROTOCOL_OPUS_PACKET,
      opus_payload,
      sizeof(opus_payload));
  if (expect(rc == GZC_ERR_CLOSED,
             "Opus send reports closed client") != 0) {
    return 1;
  }
  late_opus_callback(
      late_opus_callback_userdata,
      &fake_webrtc.peer,
      opus_payload,
      sizeof(opus_payload));
  gzc_buf_init(&received_opus_payload);
  rc = gzc_client_read_packet(
      client, -1, &received_opus_protocol, &received_opus_payload);
  if (expect(rc == GZC_ERR_CLOSED,
             "late native Opus callback is ignored after close") != 0) {
    return 1;
  }
  gzc_buf_free(&received_opus_payload, platform);
  rc = gzc_client_close(client);
  if (expect(rc == GZC_OK &&
                 fake_webrtc.opus_unregister_count == 2,
             "repeated close is idempotent") != 0) {
    return 1;
  }
  gzc_rpc_request_destroy(test_last_rpc_request);
  test_last_rpc_request = NULL;
  gzc_client_destroy(client);
  gzc_rpc_request_destroy(client_lifetime_request);
  gzc_rpc_request_destroy(client_lifetime_sibling);
  if (expect(client_close_log.count == 2u,
             "destroying already-notified requests does not notify again") !=
      0) {
    return 1;
  }

  fake_webrtc_t fake_webrtc_custom;
  memset(&fake_webrtc_custom, 0, sizeof(fake_webrtc_custom));
  fake_webrtc_custom.platform = platform;
  fake_webrtc_custom.clock = &clock;
  fake_webrtc_custom.drain_on_poll = true;
  fake_webrtc_custom.emit_low_event = true;
  gzc_buf_init(&fake_webrtc_custom.sent);
  gzc_buf_init(&fake_webrtc_custom.outgoing);
  gzc_buf_init(&fake_webrtc_custom.native_sent);
  fake_http_t fake_http_custom;
  memset(&fake_http_custom, 0, sizeof(fake_http_custom));
  fake_http_custom.platform = platform;
  gzc_webrtc_vtable_t webrtc_custom = webrtc;
  webrtc_custom.userdata = &fake_webrtc_custom;
  gzc_http_vtable_t http_custom = http;
  http_custom.userdata = &fake_http_custom;
  gzc_client_config_t config_custom = config;
  config_custom.http = &http_custom;
  config_custom.webrtc = &webrtc_custom;
  config_custom.service_write_high_water_bytes = 512u * 1024u;
  config_custom.service_write_low_water_bytes = 128u * 1024u;
  gzc_client_t *client_custom = NULL;
  rc = gzc_client_create(&config_custom, &client_custom);
  if (rc == GZC_OK) {
    rc = gzc_client_set_webrtc_media(client_custom, &media);
  }
  fake_webrtc_custom.client = client_custom;
  if (rc == GZC_OK) {
    rc = gzc_client_set_peer_add_ice_server(client_custom, test_peer_add_ice_server);
  }
  if (rc == GZC_OK) {
    rc = gzc_client_connect(client_custom);
  }
  gzc_service_channel_t *custom_channel = NULL;
  if (rc == GZC_OK) {
    rc = gzc_client_open_service_channel(client_custom, 49, 1000, &custom_channel);
  }
  if (rc == GZC_OK) {
    announce_remote_rpc(&fake_webrtc_custom, 0);
  }
  if (expect(rc == GZC_OK && fake_webrtc_custom.threshold_count == 3u &&
                 fake_webrtc_custom.threshold_values[0] == 128u * 1024u &&
                 fake_webrtc_custom.threshold_values[1] == 128u * 1024u &&
                 fake_webrtc_custom.threshold_values[2] == 128u * 1024u &&
                 fake_webrtc_custom.threshold_channels[0] == &fake_webrtc_custom.service_channels[15] &&
                 fake_webrtc_custom.threshold_channels[1] == &fake_webrtc_custom.edge_channel &&
                 fake_webrtc_custom.threshold_channels[2] == &fake_webrtc_custom.remote_channels[0],
             "custom low-water threshold applies to every service channel") != 0) {
    return 1;
  }
  gzc_rpc_frame_t custom_eos;
  memset(&custom_eos, 0, sizeof(custom_eos));
  custom_eos.type = GZC_RPC_FRAME_EOS;
  fake_webrtc_custom.buffered_amount = 300u * 1024u;
  int custom_poll_count = fake_webrtc_custom.poll_count;
  rc = gzc_service_channel_send_frame(custom_channel, &custom_eos);
  if (expect(rc == GZC_OK && fake_webrtc_custom.poll_count == custom_poll_count,
             "custom high-water allows writes above the embedded default") != 0) {
    return 1;
  }
  fake_webrtc_custom.buffered_amount = 512u * 1024u;
  rc = gzc_service_channel_send_frame(custom_channel, &custom_eos);
  if (expect(rc == GZC_OK && fake_webrtc_custom.poll_count > custom_poll_count &&
                 fake_webrtc_custom.buffered_amount == 128u * 1024u + 4u,
             "custom high-water resumes from the custom low-water boundary") != 0) {
    return 1;
  }
  gzc_service_channel_close(custom_channel);
  close_remote_rpc_with_state(
      &fake_webrtc_custom, 0, GZC_RTC_CHANNEL_ERROR);
  close_remote_rpc_with_state(
      &fake_webrtc_custom, 0, GZC_RTC_CHANNEL_ERROR);
  gzc_rtc_channel_info_t custom_event_info;
  memset(&custom_event_info, 0, sizeof(custom_event_info));
  custom_event_info.label = gzc_str_from_cstr("giznet/v1/service/32");
  custom_event_info.stream_id = 32;
  custom_event_info.ordered = true;
  custom_event_info.reliable = true;
  int close_count_before_event_terminal = fake_webrtc_custom.close_count;
  fake_emit_channel_state(
      &fake_webrtc_custom,
      &fake_webrtc_custom.service_channels[15],
      &custom_event_info,
      GZC_RTC_CHANNEL_ERROR);
  fake_emit_channel_state(
      &fake_webrtc_custom,
      &fake_webrtc_custom.service_channels[15],
      &custom_event_info,
      GZC_RTC_CHANNEL_ERROR);
  rc = gzc_client_poll(client_custom, 0);
  if (expect(
          rc == GZC_ERR_CLOSED &&
              fake_webrtc_custom.close_count ==
                  close_count_before_event_terminal + 1 &&
              fake_webrtc_custom.last_closed ==
                  &fake_webrtc_custom.packet_channel &&
              fake_webrtc_custom.stale_close_count == 0,
          "terminal Event callback closes the client without re-closing consumed channels") != 0) {
    return 1;
  }
  gzc_client_close(client_custom);
  gzc_client_destroy(client_custom);
  gzc_buf_free(&fake_webrtc_custom.sent, platform);
  gzc_buf_free(&fake_webrtc_custom.outgoing, platform);
  gzc_buf_free(&fake_webrtc_custom.native_sent, platform);

  fake_webrtc_t fake_webrtc_no_ice_hook;
  memset(&fake_webrtc_no_ice_hook, 0, sizeof(fake_webrtc_no_ice_hook));
  fake_webrtc_no_ice_hook.platform = platform;
  fake_webrtc_no_ice_hook.clock = &clock;
  fake_webrtc_no_ice_hook.drain_on_poll = true;
  fake_webrtc_no_ice_hook.emit_low_event = true;
  gzc_buf_init(&fake_webrtc_no_ice_hook.sent);
  gzc_buf_init(&fake_webrtc_no_ice_hook.outgoing);
  gzc_buf_init(&fake_webrtc_no_ice_hook.native_sent);

  fake_http_t fake_http_no_ice_hook;
  memset(&fake_http_no_ice_hook, 0, sizeof(fake_http_no_ice_hook));
  fake_http_no_ice_hook.platform = platform;

  gzc_webrtc_vtable_t webrtc_no_ice_hook = webrtc;
  webrtc_no_ice_hook.userdata = &fake_webrtc_no_ice_hook;

  gzc_http_vtable_t http_no_ice_hook = http;
  http_no_ice_hook.userdata = &fake_http_no_ice_hook;

  gzc_client_config_t config_no_ice_hook = config;
  config_no_ice_hook.http = &http_no_ice_hook;
  config_no_ice_hook.webrtc = &webrtc_no_ice_hook;

  gzc_client_t *client_no_ice_hook = NULL;
  rc = gzc_client_create(&config_no_ice_hook, &client_no_ice_hook);
  if (expect(rc == GZC_OK, "client create without ICE hook") != 0) {
    gzc_buf_free(&fake_webrtc_no_ice_hook.sent, platform);
    gzc_buf_free(&fake_webrtc_no_ice_hook.outgoing, platform);
    gzc_buf_free(&fake_webrtc_no_ice_hook.native_sent, platform);
    return 1;
  }
  rc = gzc_client_set_webrtc_media(client_no_ice_hook, &media);
  if (expect(
          rc == GZC_OK,
          "client without ICE hook still registers mandatory media") != 0) {
    gzc_client_destroy(client_no_ice_hook);
    return 1;
  }
  rc = gzc_client_connect(client_no_ice_hook);
  if (expect(rc == GZC_ERR_UNSUPPORTED, "client connect without ICE hook rejects advertised ICE metadata") != 0) {
    gzc_client_destroy(client_no_ice_hook);
    gzc_buf_free(&fake_webrtc_no_ice_hook.sent, platform);
    gzc_buf_free(&fake_webrtc_no_ice_hook.outgoing, platform);
    gzc_buf_free(&fake_webrtc_no_ice_hook.native_sent, platform);
    return 1;
  }
  if (expect(fake_webrtc_no_ice_hook.ice_server_count == 0, "missing ICE hook skips advertised ICE servers") != 0) {
    gzc_client_destroy(client_no_ice_hook);
    gzc_buf_free(&fake_webrtc_no_ice_hook.sent, platform);
    gzc_buf_free(&fake_webrtc_no_ice_hook.outgoing, platform);
    gzc_buf_free(&fake_webrtc_no_ice_hook.native_sent, platform);
    return 1;
  }
  gzc_client_destroy(client_no_ice_hook);
  gzc_buf_free(&fake_webrtc_no_ice_hook.sent, platform);
  gzc_buf_free(&fake_webrtc_no_ice_hook.outgoing, platform);
  gzc_buf_free(&fake_webrtc_no_ice_hook.native_sent, platform);

  fake_webrtc_t fake_webrtc_gateway;
  memset(&fake_webrtc_gateway, 0, sizeof(fake_webrtc_gateway));
  fake_webrtc_gateway.platform = platform;
  fake_webrtc_gateway.clock = &clock;
  fake_webrtc_gateway.drain_on_poll = true;
  fake_webrtc_gateway.emit_low_event = true;
  gzc_buf_init(&fake_webrtc_gateway.sent);
  gzc_buf_init(&fake_webrtc_gateway.outgoing);
  gzc_buf_init(&fake_webrtc_gateway.native_sent);
  gzc_buf_init(&fake_webrtc_gateway.opus_sent);

  fake_http_t fake_http_gateway;
  memset(&fake_http_gateway, 0, sizeof(fake_http_gateway));
  fake_http_gateway.platform = platform;
  fake_http_gateway.expected_post_url = "http://edge.invalid:9821/edge/offer";
  fake_http_gateway.server_info_body =
      "{\"protocol\":\"gizclaw-webrtc\","
      "\"public_key\":\"8mfzTdZB1JA43QmNAMWfTfkj5GC9TJxJFveThi9tvK6J\","
      "\"ice_servers\":[{\"urls\":[\"turn:server.invalid:3478\"]}],"
      "\"transport\":{\"mode\":\"edge-gateway\","
      "\"endpoint\":\"edge.invalid:9821\","
      "\"public_key\":\"FNSseo3ePDEyJR27qEbDCSKBX4baMg826xXcanV4Huqs\","
      "\"signaling_path\":\"/edge/offer\"}}";

  gzc_webrtc_vtable_t webrtc_gateway = webrtc;
  webrtc_gateway.userdata = &fake_webrtc_gateway;
  gzc_http_vtable_t http_gateway = http;
  http_gateway.userdata = &fake_http_gateway;
  gzc_client_config_t config_gateway = config;
  config_gateway.http = &http_gateway;
  config_gateway.webrtc = &webrtc_gateway;

  gzc_client_t *client_gateway = NULL;
  rc = gzc_client_create(&config_gateway, &client_gateway);
  if (rc == GZC_OK) {
    rc = gzc_client_set_webrtc_media(client_gateway, &media);
  }
  if (rc == GZC_OK) {
    rc = gzc_client_connect(client_gateway);
  }
  if (expect(rc == GZC_OK, "gateway client connects without authoritative ICE hook") != 0 ||
      expect(fake_http_gateway.post_count == 1, "gateway offer uses Edge endpoint") != 0 ||
      expect(fake_webrtc_gateway.ice_server_count == 0, "gateway ignores authoritative ICE servers") != 0) {
    gzc_client_destroy(client_gateway);
    gzc_buf_free(&fake_webrtc_gateway.sent, platform);
    gzc_buf_free(&fake_webrtc_gateway.outgoing, platform);
    gzc_buf_free(&fake_webrtc_gateway.native_sent, platform);
    gzc_buf_free(&fake_webrtc_gateway.opus_sent, platform);
    return 1;
  }
  rc = gzc_client_send_packet(
      client_gateway,
      GZC_PROTOCOL_OPUS_PACKET,
      (const uint8_t[]){0xf8, 0x55},
      2u);
  if (expect(
          rc == GZC_OK && fake_webrtc_gateway.opus_send_count == 1,
          "gateway client uses the mandatory Opus media extension") != 0) {
    gzc_client_destroy(client_gateway);
    gzc_buf_free(&fake_webrtc_gateway.sent, platform);
    gzc_buf_free(&fake_webrtc_gateway.outgoing, platform);
    gzc_buf_free(&fake_webrtc_gateway.native_sent, platform);
    gzc_buf_free(&fake_webrtc_gateway.opus_sent, platform);
    return 1;
  }
  fake_webrtc_gateway.defer_next_service_open = true;
  fake_webrtc_gateway.close_peer_on_poll = true;
  gzc_service_channel_t *closing_channel = NULL;
  rc = gzc_client_open_service_channel(
      client_gateway, 49u, 1000, &closing_channel);
  if (expect(
          rc == GZC_ERR_CLOSED && closing_channel == NULL &&
              fake_webrtc_gateway.stale_close_count == 0,
          "peer close while opening a service channel does not reuse the freed handle") != 0) {
    gzc_client_destroy(client_gateway);
    gzc_buf_free(&fake_webrtc_gateway.sent, platform);
    gzc_buf_free(&fake_webrtc_gateway.outgoing, platform);
    gzc_buf_free(&fake_webrtc_gateway.native_sent, platform);
    gzc_buf_free(&fake_webrtc_gateway.opus_sent, platform);
    return 1;
  }
  gzc_client_destroy(client_gateway);
  gzc_buf_free(&fake_webrtc_gateway.sent, platform);
  gzc_buf_free(&fake_webrtc_gateway.outgoing, platform);
  gzc_buf_free(&fake_webrtc_gateway.native_sent, platform);
  gzc_buf_free(&fake_webrtc_gateway.opus_sent, platform);
  return test_deferred_providers(&config, &media);
}
