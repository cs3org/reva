Enhancement: Empty the recycle bin of an EOS space

Emptying the trash bin of an EOS space failed, as EOS purges a full bin
only by date. Reva now purges this year and the year before. A purge that
EOS refuses is now reported, and purging an item needs the purge
permission on the space.

https://github.com/cs3org/reva/pull/6107