-- Files a file journal group left where they were, each with the identity
-- it had when the group was intended. A later attempt uses them to tell
-- what is left of a download the group imported from what arrived since.
CREATE TABLE file_op_leftovers (
    group_id TEXT NOT NULL,
    path     TEXT NOT NULL,
    identity TEXT NOT NULL,
    PRIMARY KEY (group_id, path)
);
