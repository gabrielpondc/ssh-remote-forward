#!/bin/bash

# Define the output directory
OUTPUT_DIR="build"
mkdir -p "$OUTPUT_DIR"

# Define the module name (executable name)
APP_NAME="ssh-port-exposer"

# Define the entry point
ENTRY_POINT="./cmd/server"

# Define targets
platforms=(
    "linux/amd64"
    "linux/arm64"
    "windows/amd64"
    "windows/arm64"
    "darwin/amd64"
    "darwin/arm64"
)

for platform in "${platforms[@]}"
do
    platform_split=(${platform//\// })
    GOOS=${platform_split[0]}
    GOARCH=${platform_split[1]}
    output_name=$APP_NAME'-'$GOOS'-'$GOARCH

    if [ $GOOS = "windows" ]; then
        output_name+='.exe'
    fi

    echo "Building for $GOOS/$GOARCH..."
    env CGO_ENABLED=0 GOOS=$GOOS GOARCH=$GOARCH go build -o $OUTPUT_DIR/$output_name $ENTRY_POINT

    if [ $? -ne 0 ]; then
        echo 'An error has occurred! Aborting the script execution...'
        exit 1
    fi
done

echo "Done! Binaries are in $OUTPUT_DIR/"
