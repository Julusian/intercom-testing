# Build configuration
BIN_DIR := bin
CMD_DIR := cmd

# Binary names
INTERCOM_CLIENT := $(BIN_DIR)/intercom-client
AES67_RECEIVER := $(BIN_DIR)/aes67-receiver

# Default target
.PHONY: all
all: $(INTERCOM_CLIENT) $(AES67_RECEIVER)

# Build intercom client
$(INTERCOM_CLIENT): $(CMD_DIR)/intercom-client/main.go
	@mkdir -p $(BIN_DIR)
	go build -o $@ ./$(CMD_DIR)/intercom-client

# Build AES67 receiver
$(AES67_RECEIVER): $(CMD_DIR)/aes67-receiver/main.go
	@mkdir -p $(BIN_DIR)
	go build -o $@ ./$(CMD_DIR)/aes67-receiver

# Individual build targets
.PHONY: intercom-client
intercom-client: $(INTERCOM_CLIENT)

.PHONY: aes67-receiver
aes67-receiver: $(AES67_RECEIVER)

# Clean built binaries
.PHONY: clean
clean:
	rm -rf $(BIN_DIR)

# Run intercom client
.PHONY: run-intercom
run-intercom: $(INTERCOM_CLIENT)
	./$(INTERCOM_CLIENT)

# Run AES67 receiver with default settings
.PHONY: run-aes67
run-aes67: $(AES67_RECEIVER)
	./$(AES67_RECEIVER)

# Run AES67 receiver with custom settings
.PHONY: run-aes67-custom
run-aes67-custom: $(AES67_RECEIVER)
	./$(AES67_RECEIVER) -addr=$(ADDR) -port=$(PORT)

# Help
.PHONY: help
help:
	@echo "Available targets:"
	@echo "  all              - Build both binaries (default)"
	@echo "  intercom-client  - Build intercom client only"
	@echo "  aes67-receiver   - Build AES67 receiver only"
	@echo "  clean           - Remove built binaries"
	@echo "  run-intercom    - Build and run intercom client"
	@echo "  run-aes67       - Build and run AES67 receiver (default: 239.69.83.1:5004)"
	@echo "  run-aes67-custom - Build and run AES67 receiver with ADDR and PORT vars"
	@echo "  help            - Show this help"
	@echo ""
	@echo "Examples:"
	@echo "  make"
	@echo "  make aes67-receiver"
	@echo "  make run-aes67"
	@echo "  make run-aes67-custom ADDR=239.1.2.3 PORT=5006"