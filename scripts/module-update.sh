# Replace these values with the old and new module names
export CUR="github.com/Franco-from-Owlish/streamy-backend"
export NEW="github.com/franco-grobler/streamy-backend"

# Update go.mod and then replace import paths in all .go files
go mod edit -module ${NEW}

go_files=$(rg --type "go" -g "go.mod" -e "Franco-from-Owlish" --files)

for file in $go_files; do
  sed -i "s/Franco-from-Owlish/franco-grobler/g" "$file"
done
